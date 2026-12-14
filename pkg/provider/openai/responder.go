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
	"github.com/adrianliechti/wingman/pkg/provider/tools/computeruse"
	"github.com/adrianliechti/wingman/pkg/provider/tools/shell"
	"github.com/adrianliechti/wingman/pkg/provider/tools/texteditor"
	"github.com/adrianliechti/wingman/pkg/provider/tools/toolsearch"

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
	protocol := adapter.Protocol{Tools: responseTools(r.model), Compaction: adapter.EncryptedCompaction}
	return protocol.Complete(ctx, messages, options, r.complete)
}

// Responses-compatible endpoints and opaque deployment names default to
// ordinary functions. A proxy may also expose a known OpenAI model ID.
func responseTools(model string) tools.Adapter {
	adapter := tools.Adapter{NativeAllowed: true}
	model, ok := strings.CutPrefix(strings.ToLower(model), "gpt-")
	if !ok {
		return adapter
	}
	version, variant, _ := strings.Cut(model, "-")
	switch version {
	case "5.4", "5.5", "5.6":
		adapter.NativeSearch = true
	case "6", "6.1", "6.2", "6.3":
		adapter.NativeSearch = true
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
		var toolDecoder responseToolDecoder
		var completed completedResponseOutput
		seenSearchOutputs := make(map[int64]bool)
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

		reconcileItem := func(output responses.ResponseOutputItemUnion, index int64) bool {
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
			default:
				content, err := toolDecoder.decode(item, responseID, index)
				if err != nil {
					yield(nil, err)
					return false
				}
				if call := content.ToolCall; call != nil {
					return reconcileToolCall(*call, responseHasArguments(output))
				}
				if content.ToolResult != nil && !seenSearchOutputs[index] {
					seenSearchOutputs[index] = true
					return emit(content, "")
				}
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
			for i, item := range items {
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
				if !known && !reconcileItem(item, int64(i)) {
					return
				}
			}
			var output []provider.Content
			if response.JSON.Output.Valid() || completed.refreshed {
				var err error
				output, err = finalResponseContent(items, responseID, status, closedReasoningSignatures, emittedToolCalls)
				if err != nil {
					yield(nil, err)
					return
				}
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
					if !emit(provider.ToolCallContent(provider.ToolCall{ID: item.CallID, Async: item.Async, Name: item.Name, Namespace: item.Namespace}), "") {
						return
					}

				case responses.ResponseCustomToolCall:
					itemToCallID[item.ID] = item.CallID
					if !emit(provider.ToolCallContent(provider.ToolCall{ID: item.CallID, Async: item.Async, Kind: provider.ToolKindCustom, Name: item.Name, Namespace: item.Namespace}), "") {
						return
					}

				case responses.ResponseApplyPatchToolCall:
					if !emit(provider.ToolCallContent(provider.ToolCall{ID: item.CallID, Kind: provider.ToolKindTextEditor, Name: "apply_patch"}), "") {
						return
					}

				case responses.ResponseComputerToolCall:
					if !emit(provider.ToolCallContent(provider.ToolCall{ID: item.CallID, Kind: provider.ToolKindComputer, Name: "computer"}), "") {
						return
					}

				case responses.ResponseFunctionShellToolCall:
					if !emit(provider.ToolCallContent(provider.ToolCall{ID: item.CallID, Kind: provider.ToolKindShell, Name: shell.NameShell}), "") {
						return
					}

				case responses.ResponseOutputItemLocalShellCall:
					if !emit(provider.ToolCallContent(provider.ToolCall{ID: item.CallID, Kind: provider.ToolKindShell, Name: shell.NameLocalShell}), "") {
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

			case responses.ResponseCustomToolCallInputDeltaEvent:
				callID := callIDForItem(event.ItemID)
				if !emit(provider.ToolCallContent(provider.ToolCall{ID: callID, Arguments: event.Delta}), "") {
					return
				}

			case responses.ResponseFunctionCallArgumentsDoneEvent:
				if !reconcileToolCall(provider.ToolCall{ID: callIDForItem(event.ItemID), Arguments: event.Arguments}, event.JSON.Arguments.Valid()) {
					return
				}
			case responses.ResponseCustomToolCallInputDoneEvent:
				if !reconcileToolCall(provider.ToolCall{ID: callIDForItem(event.ItemID), Arguments: event.Input}, event.JSON.Input.Valid()) {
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
				if !reconcileItem(event.Item, event.OutputIndex) {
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
	messages, err = toolsearch.ResolveResults(messages, options.Tools)
	if err != nil {
		return nil, err
	}

	hasConfigurationUpdate := containsConfigurationUpdate(messages)
	if hasConfigurationUpdate && options.CompactionOptions != nil && options.CompactionOptions.Threshold > 0 {
		return nil, &provider.ProviderError{
			Kind:    provider.ErrorKindInvalidArgument,
			Type:    "invalid_request_error",
			Message: "configuration_update cannot be combined with automatic compaction",
		}
	}

	input, err := r.convertResponsesInput(messages, r.isOpenAI() && freeformPatchTool(options.Tools))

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

// freeformPatchTool reports whether apply_patch was declared in its freeform
// (grammar) form. Calls and results then replay as custom_tool_call items so
// multi-file envelopes survive verbatim.
func freeformPatchTool(tools []provider.Tool) bool {
	for _, t := range tools {
		if t.Kind == provider.ToolKindTextEditor && t.Name != texteditor.NameTextEditor && t.Format != nil {
			return true
		}
	}

	return false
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

func (r *Responder) convertResponsesInput(messages []provider.Message, freeformPatch bool) (responses.ResponseNewParamsInputUnion, error) {
	var separated []provider.Message
	for _, message := range sanitizeToolIDs(messages) {
		for _, part := range message.SplitMessages() {
			separated = append(separated, toolsearch.SplitResults(part)...)
		}
	}
	messages = separated

	var result []responses.ResponseInputItemUnionParam
	loadedTools := map[string]provider.Tool{}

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
					switch c.ToolResult.Kind {
					case provider.ToolKindTextEditor:
						if !r.isOpenAI() {
							// emulated function tool — replay as function_call_output
							result = append(result, responses.ResponseInputItemUnionParam{
								OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
									CallID: openai.String(c.ToolResult.ID),
									Output: toolResultOutputUnion(c.ToolResult),
								},
							})
							continue
						}

						if freeformPatch {
							// pairs with the custom_tool_call replay above
							result = append(result, responses.ResponseInputItemUnionParam{
								OfCustomToolCallOutput: &responses.ResponseCustomToolCallOutputParam{
									CallID: c.ToolResult.ID,
									Output: customToolResultOutputUnion(c.ToolResult),
								},
							})
							continue
						}

						output := &responses.ResponseInputItemApplyPatchCallOutputParam{
							CallID: c.ToolResult.ID,
							Status: "completed",
						}
						if c.ToolResult.Status == provider.ToolResultFailed {
							output.Status = "failed"
						}

						var texts []string
						for _, p := range c.ToolResult.Parts {
							if p.Text != "" {
								texts = append(texts, p.Text)
							}
						}

						if len(texts) > 0 {
							output.Output = openai.String(strings.Join(texts, "\n"))
						}

						result = append(result, responses.ResponseInputItemUnionParam{
							OfApplyPatchCallOutput: output,
						})

					case provider.ToolKindComputer:
						if !r.isOpenAI() {
							// emulated function tool — replay as function_call_output
							result = append(result, responses.ResponseInputItemUnionParam{
								OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
									CallID: openai.String(c.ToolResult.ID),
									Output: toolResultOutputUnion(c.ToolResult),
								},
							})
							continue
						}

						result = append(result, responses.ResponseInputItemUnionParam{
							OfComputerCallOutput: computerCallOutputParam(c.ToolResult),
						})

					case provider.ToolKindShell:
						if item, ok := shellCallOutputParam(c.ToolResult, r.isOpenAI()); ok {
							result = append(result, item)
						} else {
							// emulated function tool — replay as function_call_output
							result = append(result, responses.ResponseInputItemUnionParam{
								OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
									CallID: openai.String(c.ToolResult.ID),
									Output: toolResultOutputUnion(c.ToolResult),
								},
							})
						}

					case provider.ToolKindCustom:
						result = append(result, responses.ResponseInputItemUnionParam{
							OfCustomToolCallOutput: &responses.ResponseCustomToolCallOutputParam{
								CallID: c.ToolResult.ID,
								Output: customToolResultOutputUnion(c.ToolResult),
							},
						})

					case provider.ToolKindToolSearch:
						status, payload := toolsearch.Output(*c.ToolResult)
						loaded := toolsearch.Tools(payload)
						maps.Copy(loadedTools, provider.ToolAliases(loaded))
						for _, tool := range loaded {
							if len(tool.Tools) == 0 {
								// Responses loads a top-level deferred function into
								// an implicit namespace with that function's name.
								loadedTools[tool.Name] = provider.Tool{Name: tool.Name, Namespace: tool.Name}
							}
						}
						tso := &responses.ResponseToolSearchOutputItemParam{
							Status: responses.ResponseToolSearchOutputItemParamStatus(status),
							Tools:  []responses.ResponseToolSearchOutputItemParamToolUnion{},
						}
						if c.ToolResult.Execution == "client" && c.ToolResult.ID != "" {
							tso.CallID = openai.String(c.ToolResult.ID)
						} else {
							tso.CallID = param.Null[string]()
						}
						if c.ToolResult.Execution != "" {
							tso.Execution = responses.ResponseToolSearchOutputItemParamExecution(c.ToolResult.Execution)
						}
						var raw []jsontext.Value
						if err := json.Unmarshal(payload, &raw); err != nil {
							return responses.ResponseNewParamsInputUnion{}, err
						}
						for _, tool := range raw {
							tso.Tools = append(tso.Tools, param.Override[responses.ResponseToolSearchOutputItemParamToolUnion](tool))
						}
						result = append(result, responses.ResponseInputItemUnionParam{
							OfToolSearchOutput: tso,
						})

					default:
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
					if c.ToolCall.Namespace == "" {
						call := provider.UnflattenToolCall(loadedTools, *c.ToolCall)
						c.ToolCall = &call
					}

					switch c.ToolCall.Kind {
					case provider.ToolKindTextEditor:
						if c.ToolCall.Name == texteditor.NameTextEditor || !r.isOpenAI() {
							args := c.ToolCall.Arguments

							// the emulated function dialect is single-op;
							// envelopes degrade to their first operation
							if texteditor.IsEnvelope(args) {
								args = texteditor.ParseEnvelope(args).Args()
							}

							// emulated function tool — replay as function_call
							result = append(result, responses.ResponseInputItemUnionParam{
								OfFunctionCall: responseFunctionCallParam(*c.ToolCall, c.ToolCall.Name, args),
							})
							continue
						}

						if freeformPatch {
							input := c.ToolCall.Arguments

							if !texteditor.IsEnvelope(input) {
								input = texteditor.ParseOperation(input).Envelope()
							}

							result = append(result, responses.ResponseInputItemUnionParam{
								OfCustomToolCall: responseCustomToolCallParam(*c.ToolCall, texteditor.NameApplyPatch, input),
							})
							continue
						}

						operation := texteditor.ParseOperation(c.ToolCall.Arguments)

						// the typed item cannot express multiple files —
						// envelopes degrade to their first operation
						if texteditor.IsEnvelope(c.ToolCall.Arguments) {
							operation = texteditor.ParseEnvelope(c.ToolCall.Arguments)
						}

						result = append(result, responses.ResponseInputItemUnionParam{
							OfApplyPatchCall: &responses.ResponseInputItemApplyPatchCallParam{
								CallID:    c.ToolCall.ID,
								Status:    "completed",
								Operation: applyPatchOperationUnion(operation),
							},
						})

					case provider.ToolKindComputer:
						if !r.isOpenAI() {
							// emulated function tool — replay as function_call
							result = append(result, responses.ResponseInputItemUnionParam{
								OfFunctionCall: responseFunctionCallParam(*c.ToolCall, c.ToolCall.Name, c.ToolCall.Arguments),
							})
							continue
						}

						item := computerCallParam(*c.ToolCall)
						result = append(result, responses.ResponseInputItemUnionParam{
							OfComputerCall: &item,
						})

					case provider.ToolKindShell:
						if item, ok := shellCallParam(*c.ToolCall, r.isOpenAI()); ok {
							result = append(result, item)
						} else {
							// emulated function tool — replay as function_call
							result = append(result, responses.ResponseInputItemUnionParam{
								OfFunctionCall: responseFunctionCallParam(*c.ToolCall, c.ToolCall.Name, c.ToolCall.Arguments),
							})
						}

					case provider.ToolKindCustom:
						custom := responseCustomToolCallParam(*c.ToolCall, c.ToolCall.Name, c.ToolCall.Arguments)
						result = append(result, responses.ResponseInputItemUnionParam{
							OfCustomToolCall: custom,
						})

					case provider.ToolKindToolSearch:
						ts := &responses.ResponseInputItemToolSearchCallParam{
							Status: "completed",
						}
						if c.ToolCall.Execution == "client" && c.ToolCall.ID != "" {
							ts.CallID = openai.String(c.ToolCall.ID)
						} else {
							ts.CallID = param.Null[string]()
						}
						if c.ToolCall.Execution != "" {
							ts.Execution = c.ToolCall.Execution
						}
						if c.ToolCall.Arguments != "" {
							args := jsontext.Value(c.ToolCall.Arguments)
							if args.IsValid() {
								ts.Arguments = args
							} else {
								ts.Arguments = c.ToolCall.Arguments
							}
						}
						result = append(result, responses.ResponseInputItemUnionParam{
							OfToolSearchCall: ts,
						})

					default:
						fc := responseFunctionCallParam(*c.ToolCall, c.ToolCall.Name, c.ToolCall.Arguments)
						result = append(result, responses.ResponseInputItemUnionParam{
							OfFunctionCall: fc,
						})
					}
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

func responseFunctionCallParam(call provider.ToolCall, name, arguments string) *responses.ResponseFunctionToolCallParam {
	item := &responses.ResponseFunctionToolCallParam{
		CallID:    call.ID,
		Name:      name,
		Arguments: arguments,
	}
	if call.Namespace != "" {
		item.Namespace = openai.String(call.Namespace)
	}
	if call.Async {
		item.Async = openai.Bool(true)
	}
	return item
}

func responseCustomToolCallParam(call provider.ToolCall, name, input string) *responses.ResponseCustomToolCallParam {
	item := &responses.ResponseCustomToolCallParam{
		CallID: call.ID,
		Name:   name,
		Input:  input,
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
	if len(r.Parts) == 0 {
		return responses.ResponseInputItemFunctionCallOutputOutputUnionParam{
			OfString: openai.String(""),
		}
	}

	if len(r.Parts) == 1 && r.Parts[0].File == nil {
		return responses.ResponseInputItemFunctionCallOutputOutputUnionParam{
			OfString: openai.String(r.Parts[0].Text),
		}
	}

	items := make(responses.ResponseFunctionCallOutputItemListParam, 0, len(r.Parts))

	for _, p := range r.Parts {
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

func customToolResultOutputUnion(r *provider.ToolResult) responses.ResponseCustomToolCallOutputOutputUnionParam {
	if len(r.Parts) == 0 {
		return responses.ResponseCustomToolCallOutputOutputUnionParam{
			OfString: openai.String(""),
		}
	}

	if len(r.Parts) == 1 && r.Parts[0].File == nil {
		return responses.ResponseCustomToolCallOutputOutputUnionParam{
			OfString: openai.String(r.Parts[0].Text),
		}
	}

	items := make([]responses.ResponseCustomToolCallOutputOutputOutputContentListItemUnionParam, 0, len(r.Parts))

	for _, p := range r.Parts {
		if p.Text != "" {
			items = append(items, responses.ResponseCustomToolCallOutputOutputOutputContentListItemUnionParam{
				OfInputText: &responses.ResponseInputTextParam{
					Text: p.Text,
				},
			})
		}

		if p.File != nil {
			url := dataURL(p.File.ContentType, p.File.Content)

			switch {
			case isImage(p.File.ContentType):
				items = append(items, responses.ResponseCustomToolCallOutputOutputOutputContentListItemUnionParam{
					OfInputImage: &responses.ResponseInputImageParam{
						ImageURL: openai.String(url),
						Detail:   responses.ResponseInputImageDetail(p.File.ImageDetail),
					},
				})

			default:
				name := p.File.Name
				if name == "" {
					name = "file"
				}

				items = append(items, responses.ResponseCustomToolCallOutputOutputOutputContentListItemUnionParam{
					OfInputFile: &responses.ResponseInputFileParam{
						Filename: openai.String(name),
						FileData: openai.String(url),
					},
				})
			}
		}
	}

	return responses.ResponseCustomToolCallOutputOutputUnionParam{
		OfOutputContentList: items,
	}
}

func (r *Responder) convertResponsesTools(tools []provider.Tool) ([]responses.ToolUnionParam, error) {
	var result []responses.ToolUnionParam

	for _, t := range tools {
		if t.InputScoped && r.supportsAdditionalTools() {
			continue
		}

		if t.Kind == provider.ToolKindTextEditor {
			if t.Name != texteditor.NameTextEditor && r.isOpenAI() {
				// freeform (Codex) declaration — pass the grammar tool through
				// verbatim so multi-file envelopes survive end-to-end
				if t.Format != nil {
					result = append(result, responses.ToolUnionParam{
						OfCustom: customToolParam(t),
					})
					continue
				}

				result = append(result, responses.ToolUnionParam{
					OfApplyPatch: &responses.ApplyPatchToolParam{},
				})
				continue
			}

			// Anthropic dialect, or a host without the native apply_patch tool —
			// emulate as a function tool so calls and results stay in the
			// client's dialect end-to-end
			t = texteditor.FunctionTool(t)
		}

		if t.Kind == provider.ToolKindComputer {
			if t.Dialect != computeruse.DialectAnthropic && r.isOpenAI() {
				result = append(result, responses.ToolUnionParam{
					OfComputer: &responses.ComputerToolParam{},
				})
				continue
			}

			// Anthropic dialect, or a host without the native computer tool —
			// emulate as a function tool in the client's dialect
			t = computeruse.FunctionTool(t)
		}

		if t.Kind == provider.ToolKindShell {
			if r.isOpenAI() && t.Name == shell.NameShell {
				result = append(result, responses.ToolUnionParam{
					OfShell: &responses.FunctionShellToolParam{},
				})
				continue
			}

			if r.isOpenAI() && t.Name == shell.NameLocalShell {
				result = append(result, responses.ToolUnionParam{
					OfLocalShell: &responses.ToolLocalShellParam{},
				})
				continue
			}

			// bash dialect, or a host without the native shell tools — emulate
			// as a function tool in the client's dialect
			t = shell.FunctionTool(t)
		}

		if t.Kind == provider.ToolKindToolSearch {
			search := &responses.ToolSearchToolParam{}
			if t.Description != "" {
				search.Description = openai.String(t.Description)
			}
			if t.Execution != "" {
				search.Execution = responses.ToolSearchToolExecution(t.Execution)
			}
			if len(t.Parameters) > 0 {
				parameters, err := schemaFields(t.Parameters)
				if err != nil {
					return nil, err
				}
				search.Parameters = parameters
			}
			result = append(result, responses.ToolUnionParam{
				OfToolSearch: search,
			})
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
				if inner.Kind == provider.ToolKindCustom {
					ns.Tools = append(ns.Tools, responses.NamespaceToolToolUnionParam{
						OfCustom: customToolParam(inner),
					})
					continue
				}
				fn, err := functionToolParam(inner)
				if err != nil {
					return nil, err
				}
				ns.Tools = append(ns.Tools, responses.NamespaceToolToolUnionParam{
					OfFunction: &responses.NamespaceToolToolFunctionParam{
						Name: fn.Name, Description: fn.Description, Parameters: fn.Parameters,
						Strict: fn.Strict, DeferLoading: fn.DeferLoading, Async: fn.Async,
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

		if t.Kind == provider.ToolKindCustom {
			result = append(result, responses.ToolUnionParam{
				OfCustom: customToolParam(t),
			})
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
	if t.Deferred != nil && *t.Deferred {
		fn.DeferLoading = openai.Bool(true)
	}
	if t.Async != nil {
		fn.Async = openai.Bool(*t.Async)
	}
	return fn, nil
}

func customToolParam(t provider.Tool) *responses.CustomToolParam {
	custom := &responses.CustomToolParam{
		Name: t.Name,
	}

	if t.Description != "" {
		custom.Description = openai.String(t.Description)
	}

	if t.Format != nil && t.Format.Type == "grammar" && t.Format.Definition != "" {
		custom.Format = shared.CustomToolInputFormatParamOfGrammar(t.Format.Definition, t.Format.Syntax)
	}

	if t.Deferred != nil && *t.Deferred {
		custom.DeferLoading = openai.Bool(true)
	}
	if t.Async != nil {
		custom.Async = openai.Bool(*t.Async)
	}

	return custom
}

func applyPatchOperationUnion(op texteditor.Operation) responses.ResponseInputItemApplyPatchCallOperationUnionParam {
	switch op.Type {
	case "create_file":
		return responses.ResponseInputItemApplyPatchCallOperationUnionParam{
			OfCreateFile: &responses.ResponseInputItemApplyPatchCallOperationCreateFileParam{
				Path: op.Path,
				Diff: op.Diff,
			},
		}

	case "delete_file":
		return responses.ResponseInputItemApplyPatchCallOperationUnionParam{
			OfDeleteFile: &responses.ResponseInputItemApplyPatchCallOperationDeleteFileParam{
				Path: op.Path,
			},
		}

	default:
		return responses.ResponseInputItemApplyPatchCallOperationUnionParam{
			OfUpdateFile: &responses.ResponseInputItemApplyPatchCallOperationUpdateFileParam{
				Path: op.Path,
				Diff: op.Diff,
			},
		}
	}
}

// computerCallParam rebuilds a computer_call input item from the canonical
// {call_id, actions, pending_safety_checks} arguments. The SDK only offers
// typed per-action unions, so the item is injected as raw JSON.
func computerCallParam(call provider.ToolCall) responses.ResponseComputerToolCallParam {
	c := computeruse.ParseCall(call.Arguments)

	actions := c.Actions
	if actions == nil {
		actions = []map[string]any{}
	}

	checks := c.PendingSafetyChecks
	if checks == nil {
		checks = []computeruse.SafetyCheck{}
	}

	data, _ := json.Marshal(map[string]any{
		"type":    "computer_call",
		"call_id": call.ID,
		"status":  "completed",
		"actions": actions,

		"pending_safety_checks": checks,
	})

	return param.Override[responses.ResponseComputerToolCallParam](jsontext.Value(data))
}

func computerCallOutputParam(r *provider.ToolResult) *responses.ResponseInputItemComputerCallOutputParam {
	output := &responses.ResponseInputItemComputerCallOutputParam{
		CallID: r.ID,
	}

	for _, p := range r.Parts {
		if p.File != nil {
			url := dataURL(p.File.ContentType, p.File.Content)
			output.Output.ImageURL = openai.String(url)
			break
		}

		// file_id screenshots round-trip as their JSON payload (see
		// computerOutputParts in the responses server)
		var screenshot struct {
			Type     string `json:"type"`
			ImageURL string `json:"image_url"`
			FileID   string `json:"file_id"`
		}

		if err := json.Unmarshal([]byte(p.Text), &screenshot); err == nil && screenshot.Type == "computer_screenshot" {
			if screenshot.ImageURL != "" {
				output.Output.ImageURL = openai.String(screenshot.ImageURL)
			}
			if screenshot.FileID != "" {
				output.Output.FileID = openai.String(screenshot.FileID)
			}
			break
		}
	}

	if len(r.Payload) > 0 {
		var checks []computeruse.SafetyCheck

		if err := json.Unmarshal(r.Payload, &checks); err == nil {
			for _, c := range checks {
				ack := responses.ResponseInputItemComputerCallOutputAcknowledgedSafetyCheckParam{
					ID: c.ID,
				}

				if c.Code != "" {
					ack.Code = openai.String(c.Code)
				}

				if c.Message != "" {
					ack.Message = openai.String(c.Message)
				}

				output.AcknowledgedSafetyChecks = append(output.AcknowledgedSafetyChecks, ack)
			}
		}
	}

	return output
}

// shellCallParam builds the native replay item for a shell call. ok is false
// when the tool runs emulated (bash dialect or non-OpenAI host) and the call
// must replay as a function_call instead.
func shellCallParam(call provider.ToolCall, native bool) (responses.ResponseInputItemUnionParam, bool) {
	if !native {
		return responses.ResponseInputItemUnionParam{}, false
	}

	switch call.Name {
	case shell.NameShell:
		data, _ := json.Marshal(map[string]any{
			"type":    "shell_call",
			"call_id": call.ID,
			"status":  "completed",
			"action":  shell.ShellAction(call.Arguments),
		})

		item := param.Override[responses.ResponseInputItemShellCallParam](jsontext.Value(data))
		return responses.ResponseInputItemUnionParam{OfShellCall: &item}, true

	case shell.NameLocalShell:
		action := shell.LocalShellAction(call.Arguments)

		if _, ok := action["env"]; !ok {
			action["env"] = map[string]string{}
		}

		data, _ := json.Marshal(map[string]any{
			"type":    "local_shell_call",
			"id":      "lsc_" + call.ID,
			"call_id": call.ID,
			"status":  "completed",
			"action":  action,
		})

		item := param.Override[responses.ResponseInputItemLocalShellCallParam](jsontext.Value(data))
		return responses.ResponseInputItemUnionParam{OfLocalShellCall: &item}, true
	}

	return responses.ResponseInputItemUnionParam{}, false
}

// shellCallOutputParam rebuilds the native output item from the replay
// envelope the responses server stores in ToolResult.Payload.
func shellCallOutputParam(r *provider.ToolResult, native bool) (responses.ResponseInputItemUnionParam, bool) {
	if !native {
		return responses.ResponseInputItemUnionParam{}, false
	}

	var envelope struct {
		Type   string         `json:"type"`
		Output jsontext.Value `json:"output"`
	}

	json.Unmarshal(r.Payload, &envelope)

	if envelope.Type == "local_shell_call_output" {
		var output string
		json.Unmarshal(envelope.Output, &output)

		return responses.ResponseInputItemUnionParam{
			OfLocalShellCallOutput: &responses.ResponseInputItemLocalShellCallOutputParam{
				ID:     r.ID,
				Output: output,
			},
		}, true
	}

	output := envelope.Output

	if len(output) == 0 {
		var text strings.Builder
		for _, p := range r.Parts {
			text.WriteString(p.Text)
		}

		output, _ = json.Marshal([]map[string]any{
			{
				"stdout":  text.String(),
				"outcome": map[string]any{"type": "exit", "exit_code": 0},
			},
		})
	}

	data, _ := json.Marshal(map[string]any{
		"type":    "shell_call_output",
		"call_id": r.ID,
		"output":  output,
	})

	item := param.Override[responses.ResponseInputItemShellCallOutputParam](jsontext.Value(data))
	return responses.ResponseInputItemUnionParam{OfShellCallOutput: &item}, true
}

func computerCallToArgs(item responses.ResponseComputerToolCall) map[string]any {
	result := map[string]any{
		"call_id": item.CallID,
	}

	if len(item.PendingSafetyChecks) > 0 {
		var checks []map[string]any
		for _, c := range item.PendingSafetyChecks {
			checks = append(checks, map[string]any{"id": c.ID, "code": c.Code, "message": c.Message})
		}
		result["pending_safety_checks"] = checks
	}

	if len(item.Actions) > 0 {
		var actions []map[string]any
		for _, a := range item.Actions {
			action := map[string]any{"type": a.Type}

			switch v := a.AsAny().(type) {
			case responses.ComputerActionClick:
				action["x"] = v.X
				action["y"] = v.Y
				action["button"] = v.Button
			case responses.ComputerActionDoubleClick:
				action["x"] = v.X
				action["y"] = v.Y
			case responses.ComputerActionMove:
				action["x"] = v.X
				action["y"] = v.Y
			case responses.ComputerActionType:
				action["text"] = v.Text
			case responses.ComputerActionKeypress:
				action["keys"] = v.Keys
			case responses.ComputerActionScroll:
				action["x"] = v.X
				action["y"] = v.Y
				action["scroll_x"] = v.ScrollX
				action["scroll_y"] = v.ScrollY
			case responses.ComputerActionDrag:
				if len(v.Path) > 0 {
					var path []map[string]any
					for _, p := range v.Path {
						path = append(path, map[string]any{"x": p.X, "y": p.Y})
					}
					action["path"] = path
				}
			}

			actions = append(actions, action)
		}
		result["actions"] = actions
	}

	return result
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
