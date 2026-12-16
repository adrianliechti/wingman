package openai

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"iter"
	"maps"
	"mime"
	"slices"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/adapter"
	"github.com/adrianliechti/wingman/pkg/provider/tools"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/packages/param"
	"github.com/openai/openai-go/v4/responses"
	"github.com/openai/openai-go/v4/shared"
)

var _ provider.Completer = (*Responder)(nil)

type Responder struct {
	*Config
	responses responses.ResponseService
}

func NewResponder(url, model string, options ...Option) (*Responder, error) {
	cfg := &Config{
		url:   url,
		model: model,
	}

	for _, option := range options {
		option(cfg)
	}

	return &Responder{
		Config:    cfg,
		responses: responses.NewResponseService(cfg.Options()...),
	}, nil
}

func (r *Responder) Complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	protocol := adapter.Protocol{Tools: r.responseTools(), Compaction: adapter.EncryptedCompaction}
	return protocol.Complete(ctx, messages, options, r.complete)
}

// Responses-compatible endpoints and opaque deployment names default to
// ordinary functions. A proxy may also expose a known OpenAI model ID.
func (r *Responder) responseTools() tools.Adapter {
	adapter := tools.Adapter{NativeAllowed: true, FunctionErrorsAsText: true, StrictCustom: r.strictCustomTools()}
	model, ok := strings.CutPrefix(strings.ToLower(r.model), "gpt-")
	if !ok {
		return adapter
	}
	version, variant, _ := strings.Cut(model, "-")
	switch version {
	case "6", "6.1", "6.2", "6.3":
		if variant == "astra" || strings.HasPrefix(variant, "astra-") {
			adapter.Async = provider.AsyncByDeclaration
		}
	}
	return adapter
}

func (r *Responder) complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		emitted := false
		forward := yield
		yield = func(delta *provider.Completion, err error) bool {
			if delta != nil {
				emitted = true
			}
			return forward(delta, err)
		}

		req, err := r.convertResponsesRequest(messages, options)

		if err != nil {
			yield(nil, provider.InvalidRequest(err))
			return
		}

		// The Responses API has no stop parameter — cut the stream instead
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		stops := newStopFilter(options.Stop)

		if stops != nil {
			inner := yield

			yield = func(c *provider.Completion, err error) bool {
				c, hit := stops.filter(c)

				if !inner(c, err) {
					return false
				}

				if hit {
					cancel()
					return false
				}

				return true
			}
		}

		stream := r.responses.NewStreaming(ctx, *req)
		defer stream.Close()

		// Maps item ID → call ID for function tool calls.
		// ResponseFunctionCallArgumentsDeltaEvent uses item_id, but downstream
		// consumers identify tool calls by call_id (used in function_call_output).
		itemToCallID := make(map[string]string)
		callIDForItem := func(itemID string) string {
			if id := itemToCallID[itemID]; id != "" {
				return id
			}
			return itemID
		}
		seenCompactions := make(map[string]struct{})

		var responseID, responseModel string
		var reasoningContext provider.ReasoningContext
		var inputTransformations *[]provider.InputTransformation
		var tier provider.Tier
		completed := completedResponseOutput{defaultTools: defaultNamespaceTools(options.Tools)}
		var activeReasoning string
		var snapshots provider.ReasoningSnapshots
		closedReasoningSignatures := make(map[string]string)
		emittedToolCalls := make(map[string]provider.ToolCall)
		type partKey struct {
			kind  string
			item  string
			index int64
		}
		emittedParts := make(map[partKey]*strings.Builder)
		messagePhases := make(map[string]provider.MessagePhase)
		closedText := make(map[partKey]bool)
		var activeText partKey
		closeText := func() {
			if _, ok := emittedParts[activeText]; ok {
				closedText[activeText] = true
			}
		}

		emit := func(content provider.Content, status provider.CompletionStatus) bool {
			// Some compatible servers omit item.done. Once the stream moves
			// on, the terminal copy still belongs to the earlier output slot.
			if activeReasoning != "" && (content.Reasoning == nil || activeReasoning != content.Reasoning.ID) {
				if _, closed := closedReasoningSignatures[activeReasoning]; !closed {
					closedReasoningSignatures[activeReasoning] = ""
				}
				activeReasoning = ""
			}
			if content.Reasoning != nil {
				activeReasoning = content.Reasoning.ID
			}
			if content.ToolCall != nil || content.Reasoning != nil || content.Compaction != nil {
				closeText()
			}
			if call := content.ToolCall; call != nil && call.ID != "" {
				seen := emittedToolCalls[call.ID]
				seen.ID = call.ID
				if call.Name != "" {
					seen.Name = call.Name
				}
				if call.Kind != "" {
					seen.Kind = call.Kind
				}
				if call.Namespace != "" {
					seen.Namespace = call.Namespace
				}
				seen.Async = seen.Async || call.Async
				seen.Arguments += call.Arguments
				emittedToolCalls[call.ID] = seen
			}
			return yield(&provider.Completion{
				ID:        responseID,
				Model:     responseModel,
				Status:    status,
				Reasoning: reasoningContext,
				Tier:      tier,

				Message: &provider.Message{
					Role:    provider.MessageRoleAssistant,
					Content: []provider.Content{content},
				},
			}, nil)
		}

		// Done events and the terminal snapshot are authoritative even when
		// an upstream omits argument deltas. Emit only the missing suffix.
		reconcileToolCall := func(call provider.ToolCall, hasArguments bool) bool {
			seen, exists := emittedToolCalls[call.ID]
			if !exists {
				return emit(provider.ToolCallContent(call), "")
			}
			if hasArguments {
				if !strings.HasPrefix(call.Arguments, seen.Arguments) {
					yield(nil, fmt.Errorf("openai: final arguments for tool call %s do not match streamed deltas", call.ID))
					return false
				}
				call.Arguments = strings.TrimPrefix(call.Arguments, seen.Arguments)
			} else {
				call.Arguments = ""
			}
			changed := call.Arguments != "" || call.Async && !seen.Async ||
				call.Name != "" && call.Name != seen.Name ||
				call.Namespace != "" && call.Namespace != seen.Namespace ||
				call.Kind != "" && call.Kind != seen.Kind
			return !changed || emit(provider.ToolCallContent(call), "")
		}

		// A message item starts with an ID-only part; its text and refusal
		// deltas carry the same ID so accumulators can group them.
		emitMessageStart := func(item responses.ResponseOutputMessage) bool {
			phase := provider.MessagePhase(item.Phase)
			previous, seen := messagePhases[item.ID]
			if seen && (phase == "" || phase == previous) {
				return true
			}
			if activeText.item != item.ID {
				closeText()
			}
			messagePhases[item.ID] = phase
			return emit(provider.Content{MessageID: item.ID, Phase: phase}, "")
		}

		// The SDK exposes both incremental text and full snapshots of the same
		// part. Keep the delivered prefix so each byte reaches the client once.
		emitPart := func(key partKey, delta string) bool {
			buf := emittedParts[key]
			if buf == nil {
				buf = new(strings.Builder)
				emittedParts[key] = buf
			}
			buf.WriteString(delta)
			part := provider.Part{Index: int(key.index), Text: delta}
			switch key.kind {
			case "reasoning_text":
				return emit(provider.ReasoningContent(provider.Reasoning{ID: key.item, Content: []provider.Part{part}}), "")
			case "summary_text":
				return emit(provider.ReasoningContent(provider.Reasoning{ID: key.item, Summary: []provider.Part{part}}), "")
			}
			if activeText != key {
				closeText()
			}
			activeText = key
			if _, seen := messagePhases[key.item]; !seen {
				messagePhases[key.item] = ""
			}
			if key.kind == "refusal" {
				return emit(provider.Content{MessageID: key.item, Refusal: delta}, provider.CompletionStatusRefused)
			}
			return emit(provider.Content{MessageID: key.item, Text: delta, TextPresent: true}, "")
		}
		reconcilePart := func(key partKey, final string) bool {
			var seen string
			if buf := emittedParts[key]; buf != nil {
				seen = buf.String()
				if final == seen {
					return true
				}
			}
			suffix, ok := strings.CutPrefix(final, seen)
			// A terminal reasoning copy can revise a summary even when the
			// provider omitted item.done. Its snapshot carries the replacement.
			if !ok && snapshots[key.item].ID != "" && (key.kind == "summary_text" || key.kind == "reasoning_text") {
				return true
			}
			if !ok || closedText[key] {
				yield(nil, fmt.Errorf("openai: final %s for %s does not match the delivered stream", key.kind, key.item))
				return false
			}
			return emitPart(key, suffix)
		}
		reconcileMessagePart := func(key partKey, text, refusal string) bool {
			switch key.kind {
			case "output_text":
				return reconcilePart(key, text)
			case "refusal":
				return reconcilePart(key, refusal)
			}
			return true
		}

		yieldCompaction := func(item responses.ResponseCompactionItem) bool {
			if item.EncryptedContent == "" {
				return true
			}

			key := item.ID
			if key == "" {
				key = item.EncryptedContent
			}

			if _, ok := seenCompactions[key]; ok {
				return true
			}

			seenCompactions[key] = struct{}{}

			return emit(provider.CompactionContent(provider.Compaction{
				ID:        item.ID,
				Signature: item.EncryptedContent,
			}), "")
		}

		reconcileItem := func(output responses.ResponseOutputItemUnion) bool {
			switch item := output.AsAny().(type) {
			case responses.ResponseOutputMessage:
				if !emitMessageStart(item) {
					return false
				}
				for i, part := range item.Content {
					if !reconcileMessagePart(partKey{part.Type, item.ID, int64(i)}, part.Text, part.Refusal) {
						return false
					}
				}
			case responses.ResponseReasoningItem:
				for i, part := range item.Content {
					if !reconcilePart(partKey{"reasoning_text", item.ID, int64(i)}, part.Text) {
						return false
					}
				}
				for i, part := range item.Summary {
					if !reconcilePart(partKey{"summary_text", item.ID, int64(i)}, part.Text) {
						return false
					}
				}
				sig, seen := closedReasoningSignatures[item.ID]
				if (item.ID != "" || item.EncryptedContent != "") && (!seen || item.EncryptedContent != "" && sig != item.EncryptedContent) {
					closedReasoningSignatures[item.ID] = item.EncryptedContent
					return emit(provider.ReasoningContent(provider.Reasoning{ID: item.ID, Signature: item.EncryptedContent}), "")
				}
			case responses.ResponseCompactionItem:
				return yieldCompaction(item)
			case responses.ResponseFunctionToolCall:
				return reconcileToolCall(completed.toolCall(item), responseHasArguments(output))
			}
			return true
		}

		finish := func(response responses.Response, status provider.CompletionStatus) {
			items := response.Output
			if !response.JSON.Output.Valid() && completed.refreshed {
				for _, index := range slices.Sorted(maps.Keys(completed.items)) {
					items = append(items, completed.items[index])
				}
			}
			if response.JSON.Output.Valid() && len(completed.open) > 0 {
				for _, item := range items {
					delete(completed.open, itemKey(item))
				}
				if len(completed.open) != 0 {
					yield(nil, fmt.Errorf("openai: terminal response omitted an unfinished output item"))
					return
				}
			}
			for _, item := range items {
				_, known, err := completed.position(item)
				if err != nil {
					yield(nil, err)
					return
				}
				// The SDK exposes item.done and the terminal response independently.
				// Replaying this copy as deltas would reopen a finished reasoning item.
				if _, closed := closedReasoningSignatures[item.ID]; item.Type == "reasoning" && item.ID != "" && (closed || item.ID == activeReasoning) {
					if snapshots == nil {
						snapshots = make(provider.ReasoningSnapshots)
					}
					snapshots[item.ID] = terminalReasoning(item.AsReasoning())
					if closed {
						continue
					}
					// The open item can still deliver any missing suffix or signature.
				}
				if !known && !reconcileItem(item) {
					return
				}
			}
			var output []provider.Content
			if response.JSON.Output.Valid() || completed.refreshed {
				output = completed.content(items, status, closedReasoningSignatures, emittedToolCalls)
			}
			var reason provider.StopReason
			if status == provider.CompletionStatusIncomplete && response.IncompleteDetails.Reason == "content_filter" {
				reason = provider.StopReasonRefusal
			}
			yield(&provider.Completion{
				ID:                   responseID,
				Model:                responseModel,
				Status:               status,
				StopReason:           reason,
				EndTurn:              responseEndTurn(response),
				Usage:                toResponseUsage(response.Usage),
				Reasoning:            reasoningContext,
				Tier:                 tier,
				InputTransformations: inputTransformations,
				ReasoningSnapshots:   snapshots,
				ToolStatuses:         completed.toolStatuses(items, status),
				Output:               output,
			}, nil)
		}

		for stream.Next() {
			data := stream.Current()
			// Item deltas omit the enclosing response metadata.
			if data.Response.ID != "" {
				if responseID != "" && data.Response.ID != responseID {
					yield(nil, fmt.Errorf("openai: response ID changed during stream"))
					return
				}
				responseID = data.Response.ID
			}
			if data.Response.Model != "" {
				responseModel = data.Response.Model
			}
			if data.Response.Reasoning.Context != "" {
				reasoningContext = provider.ReasoningContext(data.Response.Reasoning.Context)
			}
			if value := tierFromServiceTier(string(data.Response.ServiceTier)); value != "" {
				tier = value
			}
			if raw := data.Response.JSON.InputTransformations.Raw(); raw != "" {
				var reported []provider.InputTransformation
				if json.Unmarshal([]byte(raw), &reported) == nil && reported != nil {
					inputTransformations = &reported
				}
			}

			switch event := data.AsAny().(type) {
			case responses.ResponseCreatedEvent, responses.ResponseQueuedEvent, responses.ResponseInProgressEvent:
				updates, err := completed.refresh(data.Response.Output)
				if err != nil {
					yield(nil, err)
					return
				}
				if len(updates) > 0 && !yield(&provider.Completion{ReasoningSnapshots: updates}, nil) {
					return
				}
			case responses.ResponseOutputItemAddedEvent:
				completed.start(event.Item)
				switch item := event.Item.AsAny().(type) {
				case responses.ResponseReasoningItem:
					// The added item reserves its position. Only a finished item
					// carries ciphertext suitable for replay.
					if item.ID != "" && !emit(provider.ReasoningContent(provider.Reasoning{ID: item.ID}), "") {
						return
					}

				case responses.ResponseOutputMessage:
					if !emitMessageStart(item) {
						return
					}

				case responses.ResponseFunctionToolCall:
					itemToCallID[item.ID] = item.CallID
					call := completed.toolCall(item)
					call.Arguments = "" // Argument deltas and the final snapshot supply the input.
					if !emit(provider.ToolCallContent(call), "") {
						return
					}

				}

			case responses.ResponseContentPartAddedEvent:
				if !reconcileMessagePart(partKey{event.Part.Type, event.ItemID, event.ContentIndex}, event.Part.Text, event.Part.Refusal) {
					return
				}
			case responses.ResponseTextDeltaEvent:
				if !emitPart(partKey{"output_text", event.ItemID, event.ContentIndex}, event.Delta) {
					return
				}

			case responses.ResponseRefusalDeltaEvent:
				if !emitPart(partKey{"refusal", event.ItemID, event.ContentIndex}, event.Delta) {
					return
				}

			case responses.ResponseReasoningTextDeltaEvent:
				if !emitPart(partKey{"reasoning_text", event.ItemID, event.ContentIndex}, event.Delta) {
					return
				}

			case responses.ResponseReasoningSummaryTextDeltaEvent:
				if !emitPart(partKey{"summary_text", event.ItemID, event.SummaryIndex}, event.Delta) {
					return
				}
			case responses.ResponseReasoningSummaryPartAddedEvent:
				if !reconcilePart(partKey{"summary_text", event.ItemID, event.SummaryIndex}, event.Part.Text) {
					return
				}

			case responses.ResponseRefusalDoneEvent:
				if !reconcilePart(partKey{"refusal", event.ItemID, event.ContentIndex}, event.Refusal) {
					return
				}
			case responses.ResponseTextDoneEvent:
				if !reconcilePart(partKey{"output_text", event.ItemID, event.ContentIndex}, event.Text) {
					return
				}
			case responses.ResponseReasoningTextDoneEvent:
				if !reconcilePart(partKey{"reasoning_text", event.ItemID, event.ContentIndex}, event.Text) {
					return
				}
			case responses.ResponseReasoningSummaryTextDoneEvent:
				if !reconcilePart(partKey{"summary_text", event.ItemID, event.SummaryIndex}, event.Text) {
					return
				}
			case responses.ResponseReasoningSummaryPartDoneEvent:
				if !reconcilePart(partKey{"summary_text", event.ItemID, event.SummaryIndex}, event.Part.Text) {
					return
				}
			case responses.ResponseFunctionCallArgumentsDeltaEvent:
				callID := callIDForItem(event.ItemID)
				if !emit(provider.ToolCallContent(provider.ToolCall{ID: callID, Arguments: event.Delta}), "") {
					return
				}

			case responses.ResponseFunctionCallArgumentsDoneEvent:
				if !reconcileToolCall(provider.ToolCall{ID: callIDForItem(event.ItemID), Arguments: event.Arguments}, event.JSON.Arguments.Valid()) {
					return
				}
			case responses.ResponseContentPartDoneEvent:
				if !reconcileMessagePart(partKey{event.Part.Type, event.ItemID, event.ContentIndex}, event.Part.Text, event.Part.Refusal) {
					return
				}
			case responses.ResponseOutputItemDoneEvent:
				if err := completed.add(event.OutputIndex, event.Item); err != nil {
					yield(nil, err)
					return
				}
				if !reconcileItem(event.Item) {
					return
				}

			case responses.ResponseCompletedEvent:
				status := provider.CompletionStatusCompleted
				if event.Response.Status == responses.ResponseStatusIncomplete {
					status = provider.CompletionStatusIncomplete
				}
				finish(event.Response, status)
				return

			case responses.ResponseErrorEvent:
				retryAfter := parseRetryHeaders(jsontext.Value(event.JSON.ExtraFields["headers"].Raw()))
				yield(nil, newProviderError("", event.Code, event.Message, 0, retryAfter, nil))
				return

			case responses.ResponseFailedEvent:
				errCode := string(event.Response.Error.Code)

				msg := event.Response.Error.Message
				if msg == "" {
					if errCode != "" {
						msg = "response failed: " + errCode
					} else {
						msg = "response failed"
					}
				}

				retryAfter := parseRetryHeaders(jsontext.Value(event.Response.Error.JSON.ExtraFields["headers"].Raw()))
				yield(nil, newProviderError(event.Response.Error.Type, errCode, msg, 0, retryAfter, nil))
				return

			case responses.ResponseIncompleteEvent:
				finish(event.Response, provider.CompletionStatusIncomplete)
				return

			default:
				// Tolerate unknown/vendor-extension events silently
			}
		}

		if err := stream.Err(); err != nil && (stops == nil || !stops.done) {
			if !emitted && req.ServiceTier != "" && unsupportedTier(err) {
				fallback := *options
				fallback.Tier = ""
				r.complete(ctx, messages, &fallback)(yield)
				return
			}
			yield(nil, convertError(err))
			return
		}
		if stops == nil || !stops.done {
			yield(nil, fmt.Errorf("openai: response stream ended without a terminal event: %w", io.ErrUnexpectedEOF))
		}
	}
}

func terminalReasoning(item responses.ResponseReasoningItem) provider.Reasoning {
	r := provider.Reasoning{ID: item.ID, Signature: item.EncryptedContent}
	if item.Content != nil {
		r.Content = make([]provider.Part, len(item.Content))
		for i, part := range item.Content {
			r.Content[i] = provider.Part{Index: i, Text: part.Text}
		}
	}
	if item.Summary != nil {
		r.Summary = make([]provider.Part, len(item.Summary))
		for i, part := range item.Summary {
			r.Summary[i] = provider.Part{Index: i, Text: part.Text}
		}
	}
	return r
}

// Codex backends report the turn boundary in a field the SDK does not type.
func responseEndTurn(response responses.Response) *bool {
	var endTurn *bool
	if err := json.Unmarshal([]byte(response.JSON.ExtraFields["end_turn"].Raw()), &endTurn); err != nil {
		return nil
	}
	return endTurn
}

func (r *Responder) convertResponsesRequest(messages []provider.Message, options *provider.CompleteOptions) (*responses.ResponseNewParams, error) {
	messages = provider.ResolveInstructions(messages)
	var err error
	hasConfigurationUpdate := containsConfigurationUpdate(messages)
	if hasConfigurationUpdate && options.CompactionOptions != nil && options.CompactionOptions.Threshold > 0 {
		return nil, &provider.ProviderError{
			Kind:    provider.ErrorKindInvalidArgument,
			Type:    "invalid_request_error",
			Message: "configuration_update cannot be combined with automatic compaction",
		}
	}

	input, err := r.convertResponsesInput(messages)

	if err != nil {
		return nil, err
	}

	tools, err := r.convertResponsesTools(options.Tools)

	if err != nil {
		return nil, err
	}

	tier := serviceTier(options.Tier)
	req := &responses.ResponseNewParams{
		ServiceTier: responses.ResponseNewParamsServiceTier(tier),
		Model:       r.model,

		Store: openai.Bool(false),

		Input: input,
		Tools: tools,
	}

	if options.SafetyIdentifier != nil && r.isOpenAI() {
		req.SafetyIdentifier = openai.String(*options.SafetyIdentifier)
	}

	if truncation := options.TruncationOptions; truncation != nil {
		req.Truncation = responses.ResponseNewParamsTruncation(truncation.Mode)
	}

	if cache := options.CacheOptions; cache != nil {
		if cache.Key != "" {
			req.PromptCacheKey = openai.String(cache.Key)
		}
		if cache.Retention == provider.CacheRetentionExtended && !supportsCacheBreakpoints(r.model) {
			req.PromptCacheRetention = responses.ResponseNewParamsPromptCacheRetention24h
		}
		if cache.Mode == provider.CacheModeExplicit && supportsCacheBreakpoints(r.model) {
			req.PromptCacheOptions = responses.ResponseNewParamsPromptCacheOptions{Mode: "explicit"}
		}
		if supportsCacheBreakpoints(r.model) {
			req.PromptCacheOptions.Ttl = cacheTTL(cache.Retention)
		}
	}

	if options.ToolOptions != nil {
		req.ToolChoice = convertResponsesToolChoice(options.ToolOptions)

		if options.ToolOptions.DisableParallelToolCalls {
			req.ParallelToolCalls = openai.Bool(false)
		}
	}

	if options.ReasoningOptions != nil && !isLegacyModel(r.model) {
		reasoning := options.ReasoningOptions

		if reasoning.Context != "" {
			req.Reasoning.Context = shared.ReasoningContext(reasoning.Context)
		}

		if reasoning.IncludeSignature {
			req.Include = append(req.Include, responses.ResponseIncludableReasoningEncryptedContent)
		}

		if reasoning.IncludeSummary {
			req.Reasoning.Summary = responses.ReasoningSummaryAuto
		}

		if effort := normalizedReasoningEffort(r.model, reasoning); effort != "" {
			req.Reasoning.Effort = responses.ReasoningEffort(effort)
		}
	}

	if options.CompactionOptions != nil && options.CompactionOptions.Threshold > 0 {
		req.ContextManagement = []responses.ResponseNewParamsContextManagement{
			{
				Type:             "compaction",
				CompactThreshold: openai.Int(int64(options.CompactionOptions.Threshold)),
			},
		}
	}

	if options.CompactionOptions != nil && options.CompactionOptions.Trigger && !containsCompactionTrigger(messages) {
		trigger := responses.NewResponseInputItemCompactionTriggerParam()
		req.Input.OfInputItemList = append(req.Input.OfInputItemList, responses.ResponseInputItemUnionParam{
			OfCompactionTrigger: &trigger,
		})
	}

	if options.OutputOptions != nil {
		switch options.OutputOptions.Verbosity {
		case provider.VerbosityLow:
			req.Text.Verbosity = responses.ResponseTextConfigVerbosityLow

		case provider.VerbosityMedium:
			req.Text.Verbosity = responses.ResponseTextConfigVerbosityMedium

		case provider.VerbosityHigh:
			req.Text.Verbosity = responses.ResponseTextConfigVerbosityHigh
		}
	}

	if options.Schema != nil {
		if options.Schema.Properties == nil {
			req.Text.Format = responses.ResponseFormatTextConfigUnionParam{
				OfJSONObject: &responses.ResponseFormatJSONObjectParam{},
			}
		} else {
			properties := options.Schema.Properties

			if options.Schema.Strict != nil && *options.Schema.Strict {
				properties = ensureStrictSchema(properties)
			}

			properties, err := schemaFields(properties)
			if err != nil {
				return nil, err
			}
			schema := &responses.ResponseFormatTextJSONSchemaConfigParam{
				Name:   options.Schema.Name,
				Schema: properties,
			}

			if options.Schema.Strict != nil {
				schema.Strict = openai.Bool(*options.Schema.Strict)
			}

			if options.Schema.Description != "" {
				schema.Description = openai.String(options.Schema.Description)
			}

			req.Text.Format = responses.ResponseFormatTextConfigUnionParam{
				OfJSONSchema: schema,
			}
		}
	}

	if options.MaxTokens != nil {
		req.MaxOutputTokens = openai.Int(int64(*options.MaxTokens))
	}

	return req, nil
}

func containsConfigurationUpdate(messages []provider.Message) bool {
	for _, message := range messages {
		for _, content := range message.Content {
			if content.ConfigurationUpdate != nil {
				return true
			}
		}
	}

	return false
}

func containsCompactionTrigger(messages []provider.Message) bool {
	for _, message := range messages {
		for _, content := range message.Content {
			if content.CompactionTrigger {
				return true
			}
		}
	}

	return false
}

func (r *Responder) supportsAdditionalTools() bool {
	return r.isOpenAI() && (isGPT62(r.model) || isGPT63Astra(r.model))
}

func (r *Responder) convertResponsesInput(messages []provider.Message) (responses.ResponseNewParamsInputUnion, error) {
	var separated []provider.Message
	for _, message := range sanitizeToolIDs(messages) {
		separated = append(separated, message.SplitMessages()...)
	}
	messages = separated

	var result []responses.ResponseInputItemUnionParam

	for _, m := range messages {
		var controlItems []responses.ResponseInputItemUnionParam
		for _, content := range m.Content {
			if content.File != nil && !content.File.ImageDetail.Valid() {
				return responses.ResponseNewParamsInputUnion{}, fmt.Errorf("invalid image detail %q", content.File.ImageDetail)
			}
			if content.ToolResult != nil {
				for _, part := range content.ToolResult.Parts {
					if part.File != nil && !part.File.ImageDetail.Valid() {
						return responses.ResponseNewParamsInputUnion{}, fmt.Errorf("invalid image detail %q", part.File.ImageDetail)
					}
				}
			}
			if addition := content.AdditionalTools; addition != nil && r.supportsAdditionalTools() {
				tools, err := r.convertResponsesTools(addition.Tools)
				if err != nil {
					return responses.ResponseNewParamsInputUnion{}, err
				}
				item := &responses.ResponseInputItemAdditionalToolsParam{Tools: tools}
				if addition.ID != "" {
					item.ID = openai.String(addition.ID)
				}
				controlItems = append(controlItems, responses.ResponseInputItemUnionParam{OfAdditionalTools: item})
			}
			if content.CompactionTrigger {
				trigger := responses.NewResponseInputItemCompactionTriggerParam()
				controlItems = append(controlItems, responses.ResponseInputItemUnionParam{
					OfCompactionTrigger: &trigger,
				})
			}

			if content.ConfigurationUpdate == nil {
				continue
			}
			effort := compatibleReasoningEffort(r.model, content.ConfigurationUpdate.ReasoningEffort)
			data, err := json.Marshal(map[string]any{
				"type": "configuration_update",
				"reasoning": map[string]any{
					"effort": effort,
				},
			})
			if err != nil {
				return responses.ResponseNewParamsInputUnion{}, err
			}

			controlItems = append(controlItems,
				param.Override[responses.ResponseInputItemUnionParam](jsontext.Value(data)))
		}
		if len(controlItems) > 0 {
			result = append(result, controlItems...)
			var content []provider.Content
			for _, part := range m.Content {
				if part.ConfigurationUpdate == nil && !part.CompactionTrigger && part.AdditionalTools == nil {
					content = append(content, part)
				}
			}
			if len(content) == 0 {
				continue
			}
			m.Content = content
		}

		switch m.Role {
		case provider.MessageRoleSystem:
			message := &responses.ResponseInputItemMessageParam{
				Role: string(responses.ResponseInputMessageItemRoleSystem),
			}

			if !isLegacyModel(r.model) {
				message.Role = string(responses.ResponseInputMessageItemRoleDeveloper)
			}

			for _, c := range m.Content {
				if c.Text != "" {
					part := &responses.ResponseInputTextParam{Text: c.Text}
					if c.CacheControl != nil && supportsCacheBreakpoints(r.model) {
						part.PromptCacheBreakpoint = inputTextBreakpoint(c.CacheControl)
					}
					message.Content = append(message.Content, responses.ResponseInputContentUnionParam{OfInputText: part})
				}
			}

			if len(message.Content) > 0 {
				result = append(result, responses.ResponseInputItemUnionParam{
					OfInputMessage: message,
				})
			}

		case provider.MessageRoleUser:
			message := &responses.ResponseInputItemMessageParam{
				Role: string(responses.ResponseInputMessageItemRoleUser),
			}

			for _, c := range m.Content {
				if c.Text != "" {
					part := &responses.ResponseInputTextParam{Text: c.Text}
					if c.CacheControl != nil && supportsCacheBreakpoints(r.model) {
						part.PromptCacheBreakpoint = inputTextBreakpoint(c.CacheControl)
					}
					message.Content = append(message.Content, responses.ResponseInputContentUnionParam{OfInputText: part})
				}

				if c.File != nil {
					switch {
					case isImage(c.File.ContentType):
						part := &responses.ResponseInputImageParam{
							ImageURL: openai.String(dataURL(c.File.ContentType, c.File.Content)),
							Detail:   responses.ResponseInputImageDetail(c.File.ImageDetail),
						}
						if c.CacheControl != nil && supportsCacheBreakpoints(r.model) {
							part.PromptCacheBreakpoint = inputImageBreakpoint(c.CacheControl)
						}
						message.Content = append(message.Content, responses.ResponseInputContentUnionParam{OfInputImage: part})

					case isGPT63Astra(r.model) && strings.HasPrefix(c.File.ContentType, "audio/"):
						part, err := responseAudioParam(c.File, c.CacheControl)
						if err != nil {
							return responses.ResponseNewParamsInputUnion{}, err
						}
						message.Content = append(message.Content, responses.ResponseInputContentUnionParam{OfInputAudio: part})

					default:
						// Forward as a generic input_file — OpenAI Responses' wire
						// accepts any mime here and the model decides what it can
						// interpret. Matches the tool-result side's behavior.
						name := c.File.Name
						if name == "" {
							name = "file"
						}

						message.Content = append(message.Content, responses.ResponseInputContentUnionParam{
							OfInputFile: &responses.ResponseInputFileParam{
								Filename: openai.String(name),
								FileData: openai.String(dataURL(c.File.ContentType, c.File.Content)),
							},
						})
					}
				}

				if c.ToolResult != nil {
					output := &responses.ResponseInputItemFunctionCallOutputParam{Output: toolResultOutputUnion(c.ToolResult)}
					if c.ToolResult.ID != "" {
						output.CallID = openai.String(c.ToolResult.ID)
					}
					if c.ToolResult.Name != "" {
						output.Name = openai.String(c.ToolResult.Name)
					}
					if c.ToolResult.Namespace != "" {
						output.Namespace = openai.String(c.ToolResult.Namespace)
					}
					result = append(result, responses.ResponseInputItemUnionParam{OfFunctionCallOutput: output})
				}
			}

			if len(message.Content) > 0 {
				result = append(result, responses.ResponseInputItemUnionParam{
					OfInputMessage: message,
				})
			}

		case provider.MessageRoleAssistant:
			newMessage := func() *responses.ResponseOutputMessageParam {
				return &responses.ResponseOutputMessageParam{
					Phase: responses.ResponseOutputMessagePhase(m.Phase),
				}
			}
			message := newMessage()

			// The Responses API pairs each reasoning item with the item that
			// immediately follows it, so items must replay in encounter order.
			flushMessage := func() {
				if len(message.Content) > 0 {
					result = append(result, responses.ResponseInputItemUnionParam{
						OfOutputMessage: message,
					})
					message = newMessage()
				}
			}

			for _, c := range m.Content {
				if c.Text != "" {
					message.Content = append(message.Content, responses.ResponseOutputMessageContentUnionParam{
						OfOutputText: &responses.ResponseOutputTextParam{
							Text: c.Text,
						},
					})
				}
				if c.Refusal != "" {
					message.Content = append(message.Content, responses.ResponseOutputMessageContentUnionParam{
						OfRefusal: &responses.ResponseOutputRefusalParam{Refusal: c.Refusal},
					})
				}

				if c.Reasoning != nil {
					if c.Reasoning.Signature == "" {
						continue
					}

					reasoning := &responses.ResponseReasoningItemParam{
						ID:               c.Reasoning.ID,
						EncryptedContent: openai.String(c.Reasoning.Signature),
					}
					if reasoning.ID == "" {
						// Older Gemini histories carry only the ciphertext. Hosted OpenAI
						// accepts it on its own, while the SDK serializes an empty ID.
						if !r.endpointMatches("api.openai.com") {
							continue
						}
						reasoning.SetExtraFields(map[string]any{"id": param.Omit})
					}

					// Hosted OpenAI and Azure models replay from encrypted_content
					// alone and reject reasoning_text content ("array too long ...
					// maximum length 0"). Other Responses-compatible servers may
					// need the text next to their signature to restore reasoning.
					if !r.isOpenAI() {
						for _, part := range c.Reasoning.Content {
							if part.Text == "" {
								continue
							}
							reasoning.Content = append(reasoning.Content, responses.ResponseReasoningItemContentParam{Text: part.Text})
						}
					}

					for _, part := range c.Reasoning.Summary {
						if part.Text == "" {
							continue
						}
						reasoning.Summary = append(reasoning.Summary, responses.ResponseReasoningItemSummaryParam{Text: part.Text})
					}

					// `summary` is required by the API; an empty array preserves the
					// original structure. A placeholder part would break encrypted_content.
					if reasoning.Summary == nil {
						reasoning.Summary = []responses.ResponseReasoningItemSummaryParam{}
					}

					flushMessage()
					result = append(result, responses.ResponseInputItemUnionParam{
						OfReasoning: reasoning,
					})
				}

				if c.Compaction != nil && c.Compaction.Signature != "" {
					compaction := &responses.ResponseCompactionItemParam{
						EncryptedContent: c.Compaction.Signature,
					}

					if c.Compaction.ID != "" {
						compaction.ID = openai.String(c.Compaction.ID)
					}

					flushMessage()
					result = append(result, responses.ResponseInputItemUnionParam{
						OfCompaction: compaction,
					})
				}

				if c.ToolCall != nil {
					flushMessage()
					result = append(result, responses.ResponseInputItemUnionParam{
						OfFunctionCall: responseFunctionCallParam(c.ToolCall),
					})
				}
			}

			flushMessage()
		}
	}

	return responses.ResponseNewParamsInputUnion{
		OfInputItemList: result,
	}, nil
}

func dataURL(mediaType string, content []byte) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(content)
}

func responseAudioParam(file *provider.File, cache *provider.CacheControl) (*responses.ResponseReturnedInputAudioParam, error) {
	mediaType, params, err := mime.ParseMediaType(file.ContentType)
	if err != nil {
		return nil, err
	}
	part := &responses.ResponseReturnedInputAudioParam{
		AudioURL: openai.String(dataURL(mediaType, file.Content)),
	}
	if mediaType == "audio/pcm" {
		rate, err := provider.PCMRate(params)
		if err != nil {
			return nil, err
		}
		part.Format = responses.ResponseReturnedInputAudioFormatParam{Type: mediaType, SampleRate: openai.Int(int64(rate))}
	}
	if cache != nil {
		part.PromptCacheBreakpoint = responses.NewResponseReturnedInputAudioPromptCacheBreakpointParam()
		part.PromptCacheBreakpoint.Ttl = cacheTTL(cache.Retention)
	}
	return part, nil
}

func responseFunctionCallParam(call *provider.ToolCall) *responses.ResponseFunctionToolCallParam {
	item := &responses.ResponseFunctionToolCallParam{
		CallID:    call.ID,
		Name:      call.Name,
		Arguments: call.Arguments,
	}
	if call.Namespace != "" {
		item.Namespace = openai.String(call.Namespace)
	}
	if call.Async {
		item.Async = openai.Bool(true)
	}
	return item
}

func isImage(contentType string) bool {
	switch contentType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return true
	}

	return false
}

// toolResultOutputUnion maps provider.ToolResult.Parts to the OpenAI Responses
// function_call_output union: a plain string when there is only a single text
// part, or an array of input_text / input_image / input_file otherwise.
func toolResultOutputUnion(r *provider.ToolResult) responses.ResponseInputItemFunctionCallOutputOutputUnionParam {
	parts := r.Parts
	if len(parts) == 0 {
		return responses.ResponseInputItemFunctionCallOutputOutputUnionParam{
			OfString: openai.String(""),
		}
	}

	if len(parts) == 1 && parts[0].File == nil {
		return responses.ResponseInputItemFunctionCallOutputOutputUnionParam{
			OfString: openai.String(parts[0].Text),
		}
	}

	items := make(responses.ResponseFunctionCallOutputItemListParam, 0, len(parts))

	for _, p := range parts {
		if p.Text != "" {
			items = append(items, responses.ResponseFunctionCallOutputItemUnionParam{
				OfInputText: &responses.ResponseInputTextContentParam{
					Text: p.Text,
				},
			})
		}

		if p.File != nil {
			url := dataURL(p.File.ContentType, p.File.Content)

			switch {
			case isImage(p.File.ContentType):
				items = append(items, responses.ResponseFunctionCallOutputItemUnionParam{
					OfInputImage: &responses.ResponseInputImageContentParam{
						ImageURL: openai.String(url),
						Detail:   responses.ResponseInputImageContentDetail(p.File.ImageDetail),
					},
				})

			default:
				name := p.File.Name
				if name == "" {
					name = "file"
				}

				items = append(items, responses.ResponseFunctionCallOutputItemUnionParam{
					OfInputFile: &responses.ResponseInputFileContentParam{
						Filename: openai.String(name),
						FileData: openai.String(url),
					},
				})
			}
		}
	}

	return responses.ResponseInputItemFunctionCallOutputOutputUnionParam{
		OfResponseFunctionCallOutputItemArray: items,
	}
}

func (r *Responder) convertResponsesTools(tools []provider.Tool) ([]responses.ToolUnionParam, error) {
	var result []responses.ToolUnionParam

	for _, t := range tools {
		if t.InputScoped && r.supportsAdditionalTools() {
			continue
		}

		if len(t.Tools) > 0 {
			ns := &responses.NamespaceToolParam{
				Name:        t.Name,
				Description: t.Description,
			}

			// the upstream API requires a non-empty namespace description
			if ns.Description == "" {
				ns.Description = "Tools in the " + t.Name + " namespace."
			}

			for _, inner := range t.Tools {
				if inner.Name == "" {
					continue
				}
				fn, err := functionToolParam(inner)
				if err != nil {
					return nil, err
				}
				ns.Tools = append(ns.Tools, responses.NamespaceToolToolUnionParam{
					OfFunction: &responses.NamespaceToolToolFunctionParam{
						Name: fn.Name, Description: fn.Description, Parameters: fn.Parameters,
						Strict: fn.Strict, Async: fn.Async,
					},
				})
			}
			if len(ns.Tools) > 0 {
				result = append(result, responses.ToolUnionParam{
					OfNamespace: ns,
				})
			}
			continue
		}

		if t.Name == "" {
			continue
		}

		function, err := functionToolParam(t)
		if err != nil {
			return nil, err
		}
		result = append(result, responses.ToolUnionParam{OfFunction: function})
	}

	return result, nil
}

func functionToolParam(t provider.Tool) (*responses.FunctionToolParam, error) {
	parameters := t.Parameters
	if t.Strict != nil && *t.Strict {
		parameters = ensureStrictSchema(parameters)
	}
	parameters, err := schemaFields(parameters)
	if err != nil {
		return nil, err
	}
	fn := &responses.FunctionToolParam{Name: t.Name, Parameters: parameters}
	if t.Description != "" {
		fn.Description = openai.String(t.Description)
	}
	if t.Strict != nil {
		fn.Strict = openai.Bool(*t.Strict)
	}
	if t.Async != nil {
		fn.Async = openai.Bool(*t.Async)
	}
	return fn, nil
}

func toResponseUsage(usage responses.ResponseUsage) *provider.Usage {
	var cacheWrites *provider.CacheWriteTokensDetails
	if usage.InputTokensDetails.JSON.CacheWriteTokensDetails.Valid() {
		details := usage.InputTokensDetails.CacheWriteTokensDetails
		cacheWrites = &provider.CacheWriteTokensDetails{
			StandardTokens: int(details.Ttl30mTokens),
			ExtendedTokens: int(details.Ttl12hTokens),
		}
	}
	var reasoningTokens *int
	if usage.OutputTokensDetails.JSON.ReasoningTokens.Valid() || usage.OutputTokensDetails.ReasoningTokens > 0 {
		reasoningTokens = new(int(usage.OutputTokensDetails.ReasoningTokens))
	}

	if usage.InputTokens == 0 &&
		usage.OutputTokens == 0 &&
		usage.InputTokensDetails.CachedTokens == 0 && reasoningTokens == nil {
		return nil
	}

	return &provider.Usage{
		InputTokens:  int(usage.InputTokens),
		OutputTokens: int(usage.OutputTokens),

		ReasoningTokens: reasoningTokens,

		CacheReadInputTokens:     int(usage.InputTokensDetails.CachedTokens),
		CacheCreationInputTokens: int(usage.InputTokensDetails.CacheWriteTokens),
		CacheWriteTokensDetails:  cacheWrites,
	}
}

func convertResponsesToolChoice(opts *provider.ToolOptions) responses.ResponseNewParamsToolChoiceUnion {
	if len(opts.Allowed) == 0 {
		modes := map[provider.ToolChoice]responses.ToolChoiceOptions{
			provider.ToolChoiceNone: responses.ToolChoiceOptionsNone,
			provider.ToolChoiceAuto: responses.ToolChoiceOptionsAuto,
			provider.ToolChoiceAny:  responses.ToolChoiceOptionsRequired,
		}

		return responses.ResponseNewParamsToolChoiceUnion{
			OfToolChoiceMode: openai.Opt(modes[opts.Choice]),
		}
	}

	var tools []map[string]any

	for _, name := range opts.Allowed {
		tools = append(tools, map[string]any{"type": "function", "name": name})
	}

	mode := responses.ToolChoiceAllowedModeRequired

	if opts.Choice == provider.ToolChoiceAuto {
		mode = responses.ToolChoiceAllowedModeAuto
	}

	return responses.ResponseNewParamsToolChoiceUnion{
		OfAllowedTools: &responses.ToolChoiceAllowedParam{
			Mode:  mode,
			Tools: tools,
		},
	}
}
