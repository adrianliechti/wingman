package responses

import (
	"context"
	"encoding/json/jsontext"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/adrianliechti/wingman/pkg/jsonutil"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/web"
	"github.com/adrianliechti/wingman/server/openai/shared"

	"github.com/google/uuid"
)

func (h *Handler) handleResponses(w http.ResponseWriter, r *http.Request) {
	var req ResponsesRequest

	if err := jsonutil.UnmarshalRead(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	if err := validateConfigurationUpdates(req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	if err := req.PromptCacheOptions.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	completer, err := h.Completer(req.Model)

	if err != nil {
		writeError(w, http.StatusNotFound, shared.ModelNotFound(req.Model))
		return
	}

	if err := h.VerifyCompleterAccess(r.Context(), req.Model); err != nil {
		writeError(w, http.StatusNotFound, shared.ModelNotFound(req.Model))
		return
	}

	messages, err := toMessages(req.Input.Items, req.Instructions)

	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	tools, err := toTools(req.Tools)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	// Backends with request-wide tools need the full set. Native Responses
	// sends the marked declarations in their original input items instead.
	for _, message := range messages {
		for _, part := range message.Content {
			if part.AdditionalTools != nil {
				for _, t := range part.AdditionalTools.Tools {
					t.InputScoped = true
					tools = append(tools, t)
				}
			}
		}
	}

	options := &provider.CompleteOptions{
		SafetyIdentifier: req.SafetyIdentifier,
		Tier:             shared.ParseTier(req.Tier),
		Tools:            tools,
		ToolDecider:      h.ToolDecider(r.Context(), tools),
		ToolOptions:      toToolOptions(req.ToolChoice),

		MaxTokens: req.MaxOutputTokens,

		CacheOptions: shared.CacheOptions(req.PromptCacheKey, req.PromptCacheRetention, req.PromptCacheOptions),
	}

	if err := h.configureWeb(r.Context(), req, options, messages); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Truncation != "" {
		options.TruncationOptions = &provider.TruncationOptions{Mode: provider.TruncationMode(req.Truncation)}
	}

	if req.ParallelToolCalls != nil && !*req.ParallelToolCalls {
		if options.ToolOptions == nil {
			options.ToolOptions = &provider.ToolOptions{Choice: provider.ToolChoiceAuto}
		}

		options.ToolOptions.DisableParallelToolCalls = true
	}

	if slices.Contains(req.Include, "reasoning.encrypted_content") {
		if options.ReasoningOptions == nil {
			options.ReasoningOptions = &provider.ReasoningOptions{}
		}

		options.ReasoningOptions.IncludeSignature = true
	}

	if req.Reasoning != nil && req.Reasoning.Summary != nil {
		if summary, ok := (*req.Reasoning.Summary).(string); ok && summary != "" && summary != "disabled" {
			if options.ReasoningOptions == nil {
				options.ReasoningOptions = &provider.ReasoningOptions{}
			}

			options.ReasoningOptions.IncludeSummary = true
		}
	}

	if req.Reasoning != nil && req.Reasoning.Effort != nil {
		if options.ReasoningOptions == nil {
			options.ReasoningOptions = &provider.ReasoningOptions{}
		}

		switch *req.Reasoning.Effort {
		case ReasoningEffortNone:
			options.ReasoningOptions.Type = provider.ReasoningTypeDisabled

		case ReasoningEffortMinimal:
			options.ReasoningOptions.Effort = provider.EffortMinimal

		case ReasoningEffortLow:
			options.ReasoningOptions.Effort = provider.EffortLow

		case ReasoningEffortMedium:
			options.ReasoningOptions.Effort = provider.EffortMedium

		case ReasoningEffortHigh:
			options.ReasoningOptions.Effort = provider.EffortHigh

		case ReasoningEffortXHigh:
			options.ReasoningOptions.Effort = provider.EffortXHigh

		case ReasoningEffortMax:
			options.ReasoningOptions.Effort = provider.EffortMax
		}

		if options.ReasoningOptions.Effort != "" {
			options.ReasoningOptions.Type = provider.ReasoningTypeAdaptive
		}
	}

	if req.Reasoning != nil && req.Reasoning.Context != nil {
		if options.ReasoningOptions == nil {
			options.ReasoningOptions = &provider.ReasoningOptions{}
		}

		options.ReasoningOptions.Context = provider.ReasoningContext(*req.Reasoning.Context)
	}

	// Without a summary, reasoning stays hidden, but progress notes between
	// tool calls are output the caller would see as text on other models.
	if options.ReasoningOptions != nil && !options.ReasoningOptions.IncludeSummary {
		options.ReasoningOptions.IncludeUpdates = true
	}

	// Handle structured output configuration
	if req.Text != nil {
		if req.Text.Format != nil {
			if req.Text.Format.Type == "json_object" {
				options.Schema = &provider.Schema{
					Name: "json_object",
				}
			}

			if req.Text.Format.Type == "json_schema" && req.Text.Format.Schema != nil {
				options.Schema = &provider.Schema{
					Name:        req.Text.Format.Name,
					Description: req.Text.Format.Description,

					Strict:     req.Text.Format.Strict,
					Properties: req.Text.Format.Schema,
				}
			}
		}

		if req.Text.Verbosity != "" {
			if options.OutputOptions == nil {
				options.OutputOptions = &provider.OutputOptions{}
			}

			switch req.Text.Verbosity {
			case VerbosityLow:
				options.OutputOptions.Verbosity = provider.VerbosityLow

			case VerbosityMedium:
				options.OutputOptions.Verbosity = provider.VerbosityMedium

			case VerbosityHigh:
				options.OutputOptions.Verbosity = provider.VerbosityHigh
			}
		}
	}

	for _, cm := range req.ContextManagement {
		if cm.Type == "compaction" && cm.CompactThreshold != nil {
			options.CompactionOptions = &provider.CompactionOptions{
				Threshold: int(*cm.CompactThreshold),
			}
			break
		}
	}

	for _, item := range req.Input.Items {
		if item.Type == InputItemTypeCompactionTrigger {
			if options.CompactionOptions == nil {
				options.CompactionOptions = &provider.CompactionOptions{}
			}

			options.CompactionOptions.Trigger = true
			break
		}
	}

	if req.Stream {
		h.handleResponsesStream(w, r, req, completer, messages, options)
	} else {
		h.handleResponsesComplete(w, r, req, completer, messages, options)
	}
}

func validateConfigurationUpdates(req ResponsesRequest) error {
	previousWasUpdate := false
	var hasUpdate bool

	for _, item := range req.Input.Items {
		isUpdate := item.Type == InputItemTypeConfigurationUpdate
		if isUpdate && previousWasUpdate {
			return &shared.Error{
				Param:   "input",
				Message: "Adjacent configuration_update items are not supported.",
				Code:    "invalid_request_error",
			}
		}
		if isUpdate && (item.InputConfigurationUpdate == nil || item.InputConfigurationUpdate.Reasoning.Effort == "") {
			return &shared.Error{
				Param:   "input",
				Message: "configuration_update.reasoning.effort is required.",
				Code:    "invalid_request_error",
			}
		}

		hasUpdate = hasUpdate || isUpdate
		previousWasUpdate = isUpdate
	}

	if !hasUpdate {
		return nil
	}

	if req.Truncation == "auto" {
		return &shared.Error{
			Param:   "truncation",
			Message: "configuration_update cannot be combined with automatic truncation.",
			Code:    "invalid_request_error",
		}
	}

	for _, cm := range req.ContextManagement {
		if cm.Type == "compaction" && cm.CompactThreshold != nil {
			return &shared.Error{
				Param:   "context_management",
				Message: "configuration_update cannot be combined with automatic compaction.",
				Code:    "invalid_request_error",
			}
		}
	}

	return nil
}

func responseStatus(status provider.CompletionStatus) string {
	switch status {
	case provider.CompletionStatusIncomplete:
		return "incomplete"
	case provider.CompletionStatusFailed:
		return "failed"
	default:
		return "completed"
	}
}

// Codex samples again when a completed response reports end_turn false.
func responseEndTurn(completion *provider.Completion) *bool {
	if completion == nil || completion.Status == provider.CompletionStatusIncomplete || completion.Status == provider.CompletionStatusFailed {
		return nil
	}
	if completion.EndTurn != nil {
		return completion.EndTurn
	}
	if completion.Status == provider.CompletionStatusRefused {
		return new(true)
	}
	switch completion.StopReason {
	case provider.StopReasonEndTurn, provider.StopReasonStopSequence, provider.StopReasonRefusal:
		return new(true)
	case provider.StopReasonToolUse, provider.StopReasonPauseTurn, provider.StopReasonCompaction:
		return new(false)
	}
	// Providers without a native boundary make no claim.
	return nil
}

func itemStatus(incomplete bool) string {
	if incomplete {
		return "incomplete"
	}

	return "completed"
}

func responseModel(completion *provider.Completion, defaultModel string) string {
	if completion != nil && completion.Model != "" {
		return completion.Model
	}

	return defaultModel
}

func responseUsage(usage *provider.Usage) *Usage {
	if usage == nil {
		return nil
	}
	var reasoning *OutputTokensDetails
	if usage.HasReasoningTokens() {
		reasoning = &OutputTokensDetails{ReasoningTokens: *usage.ReasoningTokens}
	}

	return &Usage{
		InputTokens: usage.InputTokens,
		InputTokensDetails: &InputTokensDetails{
			CachedTokens:            usage.CacheReadInputTokens,
			CacheWriteTokens:        usage.CacheCreationInputTokens,
			CacheWriteTokensDetails: shared.CacheWriteDetails(usage.CacheWriteTokensDetails),
		},

		OutputTokens:        usage.OutputTokens,
		OutputTokensDetails: reasoning,

		TotalTokens: usage.InputTokens + usage.OutputTokens,
	}
}

// responseDefaults populates the OpenAI-compatible default fields on a Response.
func responseDefaults(resp *Response, req ResponsesRequest, completion *provider.Completion) {
	resp.Object = "response"
	resp.Background = false
	resp.Store = false
	resp.Tier = nil
	if completion != nil {
		if completion.InputTransformations != nil {
			resp.InputTransformations = *completion.InputTransformations
		}
		if tier := shared.ServiceTier(completion.Tier); tier != "" {
			resp.Tier = new(tier)
		}
	}

	resp.ParallelToolCalls = true
	if req.ParallelToolCalls != nil {
		resp.ParallelToolCalls = *req.ParallelToolCalls
	}

	resp.TopLogprobs = 0
	if req.Truncation != "" {
		resp.Truncation = req.Truncation
	} else {
		resp.Truncation = "disabled"
	}
	resp.SafetyIdentifier = req.SafetyIdentifier
	resp.PromptCacheKey = req.PromptCacheKey
	resp.PromptCacheRetention = req.PromptCacheRetention
	resp.PromptCacheOptions = req.PromptCacheOptions

	if req.Instructions != "" {
		resp.Instructions = &req.Instructions
	}

	resp.MaxOutputTokens = req.MaxOutputTokens

	if resp.Status == "incomplete" && resp.IncompleteDetails == nil {
		resp.IncompleteDetails = &IncompleteDetails{Reason: "max_output_tokens"}
	}
	if resp.Status == "completed" {
		resp.EndTurn = responseEndTurn(completion)
	}

	resp.Reasoning = &ResponseReasoning{Mode: "standard"}
	if req.Reasoning != nil {
		resp.Reasoning.Effort = req.Reasoning.Effort
		resp.Reasoning.Summary = req.Reasoning.Summary
	}

	// A request preference or a model-name guess is not an effective mode.
	// Leave it unavailable unless the provider reported the mode it used.
	resp.Reasoning.Context = nil
	if completion != nil {
		switch completion.Reasoning {
		case provider.ReasoningContextCurrentTurn, provider.ReasoningContextAllTurns:
			resp.Reasoning.Context = new(string(completion.Reasoning))
		}
	}

	if req.Text != nil {
		resp.Text = req.Text
	} else {
		resp.Text = &TextConfig{
			Format: &TextFormat{Type: "text"},
		}
	}

	// OpenAI always returns a format on `text`, defaulting to {"type": "text"}.
	if resp.Text.Format == nil {
		resp.Text.Format = &TextFormat{Type: "text"}
	}

	if resp.Text.Verbosity == "" {
		resp.Text.Verbosity = VerbosityMedium
	}

	// ToolChoice.MarshalJSON echoes the client's original value verbatim
	if req.ToolChoice != nil {
		resp.ToolChoice = req.ToolChoice
	} else {
		resp.ToolChoice = "auto"
	}

	if len(req.Tools) > 0 {
		tools := make([]any, len(req.Tools))
		for i, t := range req.Tools {
			// OpenAI echoes function tools with strict=true and additionalProperties=false
			if t.Type == ToolTypeFunction {
				if t.Strict == nil {
					strict := true
					t.Strict = &strict
				}
			}

			// clone before normalizing — t.Parameters is the request's map and
			// must not leak echo-only defaults into the upstream provider call
			if t.Parameters != nil {
				if _, ok := t.Parameters["additionalProperties"]; !ok {
					params := maps.Clone(t.Parameters)
					params["additionalProperties"] = false
					t.Parameters = params
				}
			}

			if t.Type == ToolTypeFunction {
				tools[i] = struct {
					Tool
					OutputSchema any `json:"output_schema"`
				}{Tool: t}
			} else {
				tools[i] = t
			}
		}
		resp.Tools = tools
	} else {
		resp.Tools = []any{}
	}

	if resp.Metadata == nil {
		resp.Metadata = map[string]any{}
	}

	resp.MaxToolCalls = req.MaxToolCalls
	for _, item := range resp.Output {
		if item.WebSearch != nil {
			resp.ToolUsage.WebSearch.NumRequests++
		}
	}
	if resp.Output == nil {
		resp.Output = []ResponseOutput{}
	}
}

// An explicit reasoning request also forwards provider-supplied content and summaries.
func reasoningPartsRequested(req ResponsesRequest) bool {
	if slices.Contains(req.Include, "reasoning.encrypted_content") {
		return true
	}
	if req.Reasoning == nil {
		return false
	}

	// Even none and minimal can return progress notes on models that think
	// between tool calls. Preserve those notes and their replayable state.
	return req.Reasoning.Effort != nil || req.Reasoning.Context != nil || req.Reasoning.Summary != nil
}

type responseOutputOptions struct {
	IncludeSources        bool
	IncludeSummary        bool
	IncludeReasoningParts bool

	Tools []Tool
}

func (o responseOutputOptions) kindOf(name string) provider.ToolKind {
	return outputKind(name, o.Tools)
}

func (o responseOutputOptions) kind(callKind provider.ToolKind, name, namespace string) provider.ToolKind {
	// A client tool_search_output can add tools to a declared namespace. The
	// adapter knows their kind.
	if namespace != "" {
		for _, t := range o.Tools {
			if t.Type == ToolTypeNamespace && t.Name == namespace {
				if k := outputKind(name, t.Tools); k != provider.ToolKindFunction {
					return k
				}
			}
		}
		return callKind
	}
	// A discovered function can itself be named tool_search. The adapter
	// sets the kind and execution mode on actual searches.
	if callKind == provider.ToolKindToolSearch {
		return callKind
	}
	if k := o.kindOf(name); k != provider.ToolKindFunction || callKind == "" {
		return k
	}
	return callKind
}

func functionCallItem(call provider.ToolCall, status string) *FunctionCallOutputItem {
	return &FunctionCallOutputItem{
		ID:        "fc_" + call.ID,
		Async:     call.Async,
		Type:      "function_call",
		Status:    status,
		Name:      call.Name,
		Namespace: call.Namespace,
		CallID:    call.ID,
		Arguments: call.Arguments,
	}
}

// messageIDs preserves native IDs and keeps fallbacks stable between streamed
// events and the final snapshot, which both address message items by index.
type messageIDs []string

func (m *messageIDs) get(index int, nativeID string) string {
	for len(*m) <= index {
		*m = append(*m, "")
	}
	if nativeID != "" {
		(*m)[index] = nativeID
	}
	if (*m)[index] == "" {
		(*m)[index] = "msg_" + uuid.NewString()
	}
	return (*m)[index]
}

func responseOutputs(message *provider.Message, ids *messageIDs, status string, opts responseOutputOptions) []ResponseOutput {
	output := []ResponseOutput{}

	if message == nil {
		return output
	}

	messageIndex := 0
	nextID := func(native string) string {
		id := ids.get(messageIndex, native)
		messageIndex++
		return id
	}
	parts := message.SplitMessages()

	for i, part := range parts {
		partStatus := "completed"
		if i == len(parts)-1 {
			partStatus = status
		}

		output = append(output, messageOutputs(&part, nextID, partStatus, opts)...)
	}

	var sources []web.Source
	for _, p := range message.Content {
		if p.ToolResult != nil && p.ToolResult.Kind == provider.ToolKindHosted {
			sources = append(sources, web.Read(p.ToolResult).Sources...)
		}
	}
	if len(sources) > 0 {
		for _, o := range output {
			if o.OutputMessage == nil {
				continue
			}
			for i, c := range o.Contents {
				if c.Type == "output_text" {
					o.Contents[i].Annotations = webAnnotations(c.Text, sources)
				}
			}
		}
	}
	return output
}

func streamResponseOutputs(event StreamEvent, ids *messageIDs, status string, opts responseOutputOptions) []ResponseOutput {
	if event.Completion == nil {
		return []ResponseOutput{}
	}
	if event.statusMessage != nil {
		streamed := responseOutputs(event.statusMessage, ids, status, opts)
		byID := make(map[string]string, len(streamed))
		for i, item := range streamed {
			if i < len(event.OutputStatuses) {
				id, _ := outputStatusField(&item)
				byID[id] = event.OutputStatuses[i]
			}
		}
		output := responseOutputs(event.Completion.Message, ids, status, opts)
		for i := range output {
			id, field := outputStatusField(&output[i])
			if s := byID[id]; field != nil && s != "" {
				*field = s
			}
		}
		return output
	}
	output := responseOutputs(event.Completion.Message, ids, status, opts)
	for i, itemStatus := range event.OutputStatuses {
		if i < len(output) && itemStatus != "" {
			setOutputStatus(&output[i], itemStatus)
		}
	}
	return output
}

func messageOutputs(message *provider.Message, nextID func(string) string, status string, opts responseOutputOptions) []ResponseOutput {
	output := []ResponseOutput{}
	// Only the item cut short by truncation is incomplete; everything that
	// finished before it stays completed. The truncated item is the last one.
	incomplete := status == "incomplete" || status == "failed"
	if incomplete {
		status = "completed"
	}

	// An emitted reasoning item, call or compaction ends the current message,
	// including when the provider omits native message IDs.
	var run provider.Message
	firstMessage := true
	flushMessage := func() {
		if len(run.Content) == 0 {
			return
		}
		// SplitMessages starts a new part for each native ID. Only the first
		// message in this part can reuse that ID and its phase.
		var id, phase string
		if firstMessage {
			id, phase = run.Content[0].MessageID, string(message.Phase)
			firstMessage = false
		}
		item := &OutputMessage{ID: nextID(id), Role: MessageRoleAssistant, Status: status, Phase: phase}
		textEmitted := false
		text := run.Text()
		refusal := run.Refusal()
		for _, part := range run.Content {
			if part.Refusal != "" && refusal != "" {
				item.Contents = append(item.Contents, OutputContent{Type: "refusal", Text: refusal})
				refusal = ""
			}
			if !textEmitted && (part.Text != "" || part.TextPresent) {
				item.Contents = append(item.Contents, OutputContent{Type: "output_text", Text: text, Annotations: []any{}, Logprobs: []any{}})
				textEmitted = true
			}
		}
		output = append(output, ResponseOutput{Type: ResponseOutputTypeMessage, OutputMessage: item})
		run.Content = run.Content[:0]
	}

	for _, content := range message.Content {
		if r := content.Reasoning; r != nil {
			projected := reasoningForOutput(*r, opts.IncludeSummary)
			if !opts.IncludeReasoningParts {
				projected = opaqueReasoning(projected)
			}
			if projected.ID != "" || projected.Text() != "" || projected.SummaryText() != "" || projected.Signature != "" {
				flushMessage()
				if projected.ID == "" {
					projected.ID = "rs_" + uuid.NewString()
				}
				output = append(output, ResponseOutput{
					Type:                ResponseOutputTypeReasoning,
					ReasoningOutputItem: reasoningOutputItem(projected, status),
				})
			}
		}

		if content.Text != "" || content.TextPresent || content.Refusal != "" {
			run.Content = append(run.Content, content)
		}

		if content.ToolCall != nil {
			flushMessage()
			call := *content.ToolCall

			switch opts.kind(call.Kind, call.Name, call.Namespace) {
			case provider.ToolKindCustom:
				output = append(output, ResponseOutput{
					Type:               ResponseOutputTypeCustomToolCall,
					CustomToolCallItem: toolCallToCustomToolCall(call, status),
				})

			case provider.ToolKindTextEditor:
				output = append(output, ResponseOutput{
					Type:               ResponseOutputTypeApplyPatchCall,
					ApplyPatchCallItem: toolCallToApplyPatchCall(call, status),
				})

			case provider.ToolKindComputer:
				output = append(output, ResponseOutput{
					Type:             ResponseOutputTypeComputerCall,
					ComputerCallItem: opts.computerCall(call, status),
				})

			case provider.ToolKindShell:
				itemType := shellOutputType(call.Name)
				output = append(output, ResponseOutput{
					Type:          itemType,
					ShellCallItem: toolCallToShellCall(call, status),
				})

			case provider.ToolKindToolSearch:
				output = append(output, ResponseOutput{
					Type:               ResponseOutputTypeToolSearchCall,
					ToolSearchCallItem: toolCallToToolSearchCall(call, status),
				})

			default:
				output = append(output, ResponseOutput{
					Type:                   ResponseOutputTypeFunctionCall,
					FunctionCallOutputItem: functionCallItem(call, status),
				})
			}
		}
		if content.ToolResult != nil && content.ToolResult.Kind == provider.ToolKindHosted {
			flushMessage()
			output = append(output, ResponseOutput{Type: "web_search_call", WebSearch: webItem(content.ToolResult, opts.IncludeSources)})
		}
		if content.ToolResult != nil && content.ToolResult.Kind == provider.ToolKindToolSearch {
			flushMessage()
			output = append(output, ResponseOutput{Type: ResponseOutputTypeToolSearchOutput, ToolSearchOutputItem: toolResultToToolSearchOutput(*content.ToolResult)})
		}

		if content.Compaction != nil && (content.Compaction.Content != "" || content.Compaction.Signature != "") {
			flushMessage()
			id := content.Compaction.ID
			if id == "" {
				id = "comp_" + uuid.NewString()
			}

			output = append(output, ResponseOutput{
				Type: ResponseOutputTypeCompaction,
				CompactionOutputItem: &CompactionOutputItem{
					ID: id,

					Type:             "compaction",
					Content:          content.Compaction.Content,
					EncryptedContent: content.Compaction.Signature,
				},
			})
		}
	}

	flushMessage()

	if incomplete && len(output) > 0 {
		setOutputStatus(&output[len(output)-1], "incomplete")
	}

	return output
}

// setOutputStatus overrides the status of whichever item variant is set.
func setOutputStatus(o *ResponseOutput, status string) {
	if _, field := outputStatusField(o); field != nil {
		*field = status
	}
}

func outputStatusField(o *ResponseOutput) (string, *string) {
	switch {
	case o.OutputMessage != nil:
		return o.OutputMessage.ID, &o.OutputMessage.Status
	case o.ReasoningOutputItem != nil:
		return o.ReasoningOutputItem.ID, &o.ReasoningOutputItem.Status
	case o.FunctionCallOutputItem != nil:
		return o.FunctionCallOutputItem.ID, &o.FunctionCallOutputItem.Status
	case o.CustomToolCallItem != nil:
		return o.CustomToolCallItem.ID, &o.CustomToolCallItem.Status
	case o.ApplyPatchCallItem != nil:
		return o.ApplyPatchCallItem.ID, &o.ApplyPatchCallItem.Status
	case o.ComputerCallItem != nil:
		return o.ComputerCallItem.ID, &o.ComputerCallItem.Status
	case o.ShellCallItem != nil:
		return o.ShellCallItem.ID, &o.ShellCallItem.Status
	case o.ToolSearchCallItem != nil:
		return o.ToolSearchCallItem.ID, &o.ToolSearchCallItem.Status
	}
	return "", nil
}

func (h *Handler) handleResponsesStream(w http.ResponseWriter, r *http.Request, req ResponsesRequest, completer provider.Completer, messages []provider.Message, options *provider.CompleteOptions) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stopKeepalive := func() {}
	defer func() { stopKeepalive() }()

	headersSent := false

	sendHeaders := func() {
		if !headersSent {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.Header().Set("X-Accel-Buffering", "no")
			headersSent = true
			w, stopKeepalive = keepResponseStreamAlive(ctx, cancel, w)
		}
	}

	// A router withholds a model's first chunks for as long as it may fail
	// over. Open the stream once the model is working, so keepalives cover a
	// long silent reasoning phase.
	ctx = provider.OnPending(ctx, func() {
		sendHeaders()
		http.NewResponseController(w).Flush()
	})

	createdAt := time.Now().Unix()

	var responseID string

	var ids messageIDs

	seqNum := 0

	// Helper to get sequence number and increment
	nextSeq := func() int {
		n := seqNum
		seqNum++
		return n
	}

	outputOpts := responseOutputOptions{
		IncludeSources:        slices.Contains(req.Include, "web_search_call.action.sources"),
		IncludeSummary:        options.ReasoningOptions != nil && options.ReasoningOptions.IncludeSummary,
		IncludeReasoningParts: reasoningPartsRequested(req),
		Tools:                 requestTools(req.Tools, req.Input.Items),
	}

	// Create initial response template
	createResponse := func(status string, output []ResponseOutput) *Response {
		resp := &Response{
			ID:        responseID,
			CreatedAt: createdAt,
			Status:    status,
			Model:     req.Model,
			Output:    output,
		}
		responseDefaults(resp, req, nil)
		return resp
	}

	// Create streaming accumulator with event handler
	var webSources []web.Source
	accumulator := NewStreamingAccumulator(func(event StreamEvent) error {
		switch event.Type {
		case StreamEventToolSearchResultAdded, StreamEventToolSearchResult:
			if event.ToolResult.Kind == provider.ToolKindHosted {
				if event.Type == StreamEventToolSearchResult {
					webSources = append(webSources, web.Read(event.ToolResult).Sources...)
				}
				return webEvents(w, event, nextSeq, outputOpts.IncludeSources)
			}
			item := ResponseOutput{Type: ResponseOutputTypeToolSearchOutput, ToolSearchOutputItem: toolResultToToolSearchOutput(*event.ToolResult)}
			kind := "response.output_item.done"
			if event.Type == StreamEventToolSearchResultAdded {
				kind = "response.output_item.added"
			}
			return writeEvent(w, kind, map[string]any{"type": kind, "sequence_number": nextSeq(), "output_index": event.OutputIndex, "item": item})
		case StreamEventResponseCreated:
			// The response is the gateway's own object. Upstream IDs identify
			// output items and are preserved there, not reused for the response.
			responseID = "resp_" + uuid.NewString()
			return writeEvent(w, "response.created", ResponseCreatedEvent{
				Type:           "response.created",
				SequenceNumber: nextSeq(),
				Response:       createResponse("in_progress", []ResponseOutput{}),
			})

		case StreamEventResponseInProgress:
			return writeEvent(w, "response.in_progress", ResponseInProgressEvent{
				Type:           "response.in_progress",
				SequenceNumber: nextSeq(),
				Response:       createResponse("in_progress", []ResponseOutput{}),
			})

		case StreamEventOutputItemAdded:
			return writeEvent(w, "response.output_item.added", OutputItemAddedEvent{
				Type:           "response.output_item.added",
				SequenceNumber: nextSeq(),
				OutputIndex:    event.OutputIndex,
				Item: &OutputItem{
					ID:      ids.get(event.MessageIndex, event.MessageID),
					Type:    "message",
					Status:  "in_progress",
					Content: []OutputContent{},
					Phase:   outputPhase(string(event.MessagePhase)),
					Role:    MessageRoleAssistant,
				},
			})

		case StreamEventContentPartAdded:
			return writeEvent(w, "response.content_part.added", ContentPartAddedEvent{
				Type:           "response.content_part.added",
				SequenceNumber: nextSeq(),
				ItemID:         ids.get(event.MessageIndex, event.MessageID),
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Part: &OutputContent{
					Type:        "output_text",
					Text:        "",
					Annotations: []any{},
					Logprobs:    []any{},
				},
			})

		case StreamEventTextDelta:
			return writeEvent(w, "response.output_text.delta", OutputTextDeltaEvent{
				Type:           "response.output_text.delta",
				SequenceNumber: nextSeq(),
				ItemID:         ids.get(event.MessageIndex, event.MessageID),
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Delta:          event.Delta,
				Logprobs:       []any{},
			})

		case StreamEventTextDone:
			return writeEvent(w, "response.output_text.done", OutputTextDoneEvent{
				Type:           "response.output_text.done",
				SequenceNumber: nextSeq(),
				ItemID:         ids.get(event.MessageIndex, event.MessageID),
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Text:           event.Text,
				Logprobs:       []any{},
			})

		case StreamEventContentPartDone:
			for i, a := range webAnnotations(event.Text, webSources) {
				const kind = "response.output_text.annotation.added"
				if err := writeEvent(w, kind, map[string]any{"type": kind, "sequence_number": nextSeq(), "output_index": event.OutputIndex, "item_id": ids.get(event.MessageIndex, event.MessageID), "content_index": event.ContentIndex, "annotation_index": i, "annotation": a}); err != nil {
					return err
				}
			}
			return writeEvent(w, "response.content_part.done", ContentPartDoneEvent{
				Type:           "response.content_part.done",
				SequenceNumber: nextSeq(),
				ItemID:         ids.get(event.MessageIndex, event.MessageID),
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Part: &OutputContent{
					Type:        "output_text",
					Text:        event.Text,
					Annotations: webAnnotations(event.Text, webSources),
					Logprobs:    []any{},
				},
			})

		case StreamEventRefusalContentPartAdded:
			return writeEvent(w, "response.content_part.added", RefusalContentPartAddedEvent{
				Type:           "response.content_part.added",
				SequenceNumber: nextSeq(),
				ItemID:         ids.get(event.MessageIndex, event.MessageID),
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Part: &RefusalContentPart{
					Type:    "refusal",
					Refusal: "",
				},
			})

		case StreamEventRefusalDelta:
			return writeEvent(w, "response.refusal.delta", RefusalDeltaEvent{
				Type:           "response.refusal.delta",
				SequenceNumber: nextSeq(),
				ItemID:         ids.get(event.MessageIndex, event.MessageID),
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Delta:          event.Delta,
			})

		case StreamEventRefusalDone:
			return writeEvent(w, "response.refusal.done", RefusalDoneEvent{
				Type:           "response.refusal.done",
				SequenceNumber: nextSeq(),
				ItemID:         ids.get(event.MessageIndex, event.MessageID),
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Refusal:        event.RefusalText,
			})

		case StreamEventRefusalContentPartDone:
			return writeEvent(w, "response.content_part.done", RefusalContentPartDoneEvent{
				Type:           "response.content_part.done",
				SequenceNumber: nextSeq(),
				ItemID:         ids.get(event.MessageIndex, event.MessageID),
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Part: &RefusalContentPart{
					Type:    "refusal",
					Refusal: event.RefusalText,
				},
			})

		case StreamEventFunctionCallAdded:
			switch outputOpts.kind(event.ToolCallKind, event.ToolCallName, event.ToolCallNamespace) {
			case provider.ToolKindCustom:
				return writeEvent(w, "response.output_item.added", CustomToolCallOutputItemAddedEvent{
					Type:           "response.output_item.added",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item: &CustomToolCallItem{
						ID:        "ctc_" + event.ToolCallID,
						Type:      "custom_tool_call",
						CallID:    event.ToolCallID,
						Status:    "in_progress",
						Name:      event.ToolCallName,
						Namespace: event.ToolCallNamespace,
						Input:     "",
						Async:     event.ToolCallAsync,
					},
				})

			case provider.ToolKindTextEditor:
				return writeEvent(w, "response.output_item.added", ApplyPatchCallOutputItemAddedEvent{
					Type:           "response.output_item.added",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item: &ApplyPatchCallItem{
						ID:     "apc_" + event.ToolCallID,
						Type:   "apply_patch_call",
						CallID: event.ToolCallID,
						Status: "in_progress",
					},
				})

			case provider.ToolKindComputer:
				return writeEvent(w, "response.output_item.added", ComputerCallOutputItemAddedEvent{
					Type:           "response.output_item.added",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           outputOpts.computerCall(provider.ToolCall{ID: event.ToolCallID}, "in_progress"),
				})

			case provider.ToolKindShell:
				itemType := shellOutputType(event.ToolCallName)

				item := &ShellCallItem{
					ID:     "sh_" + event.ToolCallID,
					Type:   string(itemType),
					CallID: event.ToolCallID,
					Status: "in_progress",
					Action: emptyShellAction(itemType),
				}

				if itemType == ResponseOutputTypeShellCall {
					item.Environment = shellLocalEnvironment
				}

				return writeEvent(w, "response.output_item.added", ShellCallOutputItemAddedEvent{
					Type:           "response.output_item.added",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           item,
				})

			case provider.ToolKindToolSearch:
				execution := event.ToolCallExecution
				if execution == "" {
					execution = "server"
				}

				return writeEvent(w, "response.output_item.added", ToolSearchCallOutputItemAddedEvent{
					Type:           "response.output_item.added",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item: &ToolSearchCallItem{
						ID:        "tsc_" + event.ToolCallID,
						Type:      "tool_search_call",
						CallID:    event.ToolCallID,
						Status:    "in_progress",
						Execution: execution,
						Arguments: jsontext.Value("{}"),
					},
				})

			default:
				call := provider.ToolCall{
					ID:        event.ToolCallID,
					Async:     event.ToolCallAsync,
					Name:      event.ToolCallName,
					Namespace: event.ToolCallNamespace,
				}
				return writeEvent(w, "response.output_item.added", FunctionCallOutputItemAddedEvent{
					Type:           "response.output_item.added",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           functionCallItem(call, "in_progress"),
				})
			}

		case StreamEventFunctionCallArgumentsDelta:
			switch outputOpts.kind(event.ToolCallKind, event.ToolCallName, event.ToolCallNamespace) {
			case provider.ToolKindCustom:
				if isApplyPatchToolCall(provider.ToolCall{Name: event.ToolCallName, Namespace: event.ToolCallNamespace}) {
					return nil
				}

				return writeEvent(w, "response.custom_tool_call_input.delta", CustomToolCallInputDeltaEvent{
					Type:           "response.custom_tool_call_input.delta",
					SequenceNumber: nextSeq(),
					ItemID:         "ctc_" + event.ToolCallID,
					OutputIndex:    event.OutputIndex,
					Delta:          event.Delta,
				})

			case provider.ToolKindTextEditor, provider.ToolKindComputer, provider.ToolKindShell, provider.ToolKindToolSearch:
				return nil

			default:
				return writeEvent(w, "response.function_call_arguments.delta", FunctionCallArgumentsDeltaEvent{
					Type:           "response.function_call_arguments.delta",
					SequenceNumber: nextSeq(),
					ItemID:         "fc_" + event.ToolCallID,
					OutputIndex:    event.OutputIndex,
					Delta:          event.Delta,
				})
			}

		case StreamEventFunctionCallArgumentsDone:
			switch outputOpts.kind(event.ToolCallKind, event.ToolCallName, event.ToolCallNamespace) {
			case provider.ToolKindCustom:
				call := provider.ToolCall{
					ID:        event.ToolCallID,
					Name:      event.ToolCallName,
					Namespace: event.ToolCallNamespace,
					Arguments: event.Arguments,
				}
				input := toolCallToCustomToolCall(call, "in_progress").Input

				return writeEvent(w, "response.custom_tool_call_input.done", CustomToolCallInputDoneEvent{
					Type:           "response.custom_tool_call_input.done",
					SequenceNumber: nextSeq(),
					ItemID:         "ctc_" + event.ToolCallID,
					OutputIndex:    event.OutputIndex,
					Input:          input,
				})

			case provider.ToolKindTextEditor, provider.ToolKindComputer, provider.ToolKindShell, provider.ToolKindToolSearch:
				return nil

			default:
				return writeEvent(w, "response.function_call_arguments.done", FunctionCallArgumentsDoneEvent{
					Type:           "response.function_call_arguments.done",
					SequenceNumber: nextSeq(),
					ItemID:         "fc_" + event.ToolCallID,
					OutputIndex:    event.OutputIndex,
					Name:           event.ToolCallName,
					Arguments:      event.Arguments,
				})
			}

		case StreamEventFunctionCallDone:
			call := provider.ToolCall{
				ID:        event.ToolCallID,
				Kind:      event.ToolCallKind,
				Async:     event.ToolCallAsync,
				Name:      event.ToolCallName,
				Namespace: event.ToolCallNamespace,
				Execution: event.ToolCallExecution,
				Arguments: event.Arguments,
			}

			status := itemStatus(event.Incomplete)

			switch outputOpts.kind(event.ToolCallKind, event.ToolCallName, event.ToolCallNamespace) {
			case provider.ToolKindCustom:
				return writeEvent(w, "response.output_item.done", CustomToolCallOutputItemDoneEvent{
					Type:           "response.output_item.done",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           toolCallToCustomToolCall(call, status),
				})

			case provider.ToolKindTextEditor:
				return writeEvent(w, "response.output_item.done", ApplyPatchCallOutputItemDoneEvent{
					Type:           "response.output_item.done",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           toolCallToApplyPatchCall(call, status),
				})

			case provider.ToolKindComputer:
				return writeEvent(w, "response.output_item.done", ComputerCallOutputItemDoneEvent{
					Type:           "response.output_item.done",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           outputOpts.computerCall(call, status),
				})

			case provider.ToolKindShell:
				return writeEvent(w, "response.output_item.done", ShellCallOutputItemDoneEvent{
					Type:           "response.output_item.done",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           toolCallToShellCall(call, status),
				})

			case provider.ToolKindToolSearch:
				return writeEvent(w, "response.output_item.done", ToolSearchCallOutputItemDoneEvent{
					Type:           "response.output_item.done",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           toolCallToToolSearchCall(call, status),
				})

			default:
				return writeEvent(w, "response.output_item.done", FunctionCallOutputItemDoneEvent{
					Type:           "response.output_item.done",
					SequenceNumber: nextSeq(),
					OutputIndex:    event.OutputIndex,
					Item:           functionCallItem(call, status),
				})
			}

		case StreamEventCompactionItemAdded:
			return writeEvent(w, "response.output_item.added", CompactionOutputItemAddedEvent{
				Type:           "response.output_item.added",
				SequenceNumber: nextSeq(),
				OutputIndex:    event.OutputIndex,
				Item: &CompactionOutputItem{
					ID:   event.CompactionID,
					Type: "compaction",
				},
			})

		case StreamEventCompactionItemDone:
			return writeEvent(w, "response.output_item.done", CompactionOutputItemDoneEvent{
				Type:           "response.output_item.done",
				SequenceNumber: nextSeq(),
				OutputIndex:    event.OutputIndex,
				Item: &CompactionOutputItem{
					ID:               event.CompactionID,
					Type:             "compaction",
					Content:          event.CompactionContent,
					EncryptedContent: event.CompactionEncryptedContent,
				},
			})

		case StreamEventReasoningItemAdded:
			if event.ReasoningID == "" {
				return nil
			}

			return writeEvent(w, "response.output_item.added", ReasoningOutputItemAddedEvent{
				Type:           "response.output_item.added",
				SequenceNumber: nextSeq(),
				OutputIndex:    event.OutputIndex,
				Item: &ReasoningOutputItem{
					ID:      event.ReasoningID,
					Type:    "reasoning",
					Status:  "in_progress",
					Summary: []ReasoningOutputSummary{},
					Content: []ReasoningOutputContentPart{},
				},
			})

		case StreamEventReasoningContentPartAdded:
			if event.ReasoningID == "" {
				return nil
			}

			return writeEvent(w, "response.content_part.added", ReasoningContentPartAddedEvent{
				Type:           "response.content_part.added",
				SequenceNumber: nextSeq(),
				ItemID:         event.ReasoningID,
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Part: &ReasoningOutputContentPart{
					Type: "reasoning_text",
					Text: "",
				},
			})

		case StreamEventReasoningTextDelta:
			if event.ReasoningID == "" {
				return nil
			}

			return writeEvent(w, "response.reasoning_text.delta", ReasoningTextDeltaEvent{
				Type:           "response.reasoning_text.delta",
				SequenceNumber: nextSeq(),
				ItemID:         event.ReasoningID,
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Delta:          event.Delta,
			})

		case StreamEventReasoningTextDone:
			if event.ReasoningID == "" {
				return nil
			}

			return writeEvent(w, "response.reasoning_text.done", ReasoningTextDoneEvent{
				Type:           "response.reasoning_text.done",
				SequenceNumber: nextSeq(),
				ItemID:         event.ReasoningID,
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Text:           event.ReasoningText,
			})

		case StreamEventReasoningContentPartDone:
			if event.ReasoningID == "" {
				return nil
			}

			return writeEvent(w, "response.content_part.done", ReasoningContentPartDoneEvent{
				Type:           "response.content_part.done",
				SequenceNumber: nextSeq(),
				ItemID:         event.ReasoningID,
				OutputIndex:    event.OutputIndex,
				ContentIndex:   event.ContentIndex,
				Part: &ReasoningOutputContentPart{
					Type: "reasoning_text",
					Text: event.ReasoningText,
				},
			})

		case StreamEventReasoningSummaryPartAdded:
			if event.ReasoningID == "" {
				return nil
			}

			return writeEvent(w, "response.reasoning_summary_part.added", ReasoningSummaryPartAddedEvent{
				Type:           "response.reasoning_summary_part.added",
				SequenceNumber: nextSeq(),
				ItemID:         event.ReasoningID,
				OutputIndex:    event.OutputIndex,
				SummaryIndex:   event.SummaryIndex,
				Part: &ReasoningOutputSummary{
					Type: "summary_text",
					Text: "",
				},
			})

		case StreamEventReasoningSummaryDelta:
			if event.ReasoningID == "" {
				return nil
			}

			return writeEvent(w, "response.reasoning_summary_text.delta", ReasoningSummaryTextDeltaEvent{
				Type:           "response.reasoning_summary_text.delta",
				SequenceNumber: nextSeq(),
				ItemID:         event.ReasoningID,
				OutputIndex:    event.OutputIndex,
				SummaryIndex:   event.SummaryIndex,
				Delta:          event.Delta,
			})

		case StreamEventReasoningSummaryDone:
			if event.ReasoningID == "" {
				return nil
			}

			return writeEvent(w, "response.reasoning_summary_text.done", ReasoningSummaryTextDoneEvent{
				Type:           "response.reasoning_summary_text.done",
				SequenceNumber: nextSeq(),
				ItemID:         event.ReasoningID,
				OutputIndex:    event.OutputIndex,
				SummaryIndex:   event.SummaryIndex,
				Text:           event.ReasoningSummary,
			})

		case StreamEventReasoningSummaryPartDone:
			if event.ReasoningID == "" {
				return nil
			}

			status := ""
			if event.Incomplete {
				status = "incomplete"
			}

			return writeEvent(w, "response.reasoning_summary_part.done", ReasoningSummaryPartDoneEvent{
				Type:           "response.reasoning_summary_part.done",
				SequenceNumber: nextSeq(),
				ItemID:         event.ReasoningID,
				OutputIndex:    event.OutputIndex,
				SummaryIndex:   event.SummaryIndex,
				Status:         status,
				Part: &ReasoningOutputSummary{
					Type: "summary_text",
					Text: event.ReasoningSummary,
				},
			})

		case StreamEventReasoningItemDone:
			if event.ReasoningID == "" {
				return nil
			}

			item := reasoningOutputItem(provider.Reasoning{ID: event.ReasoningID, Content: event.ReasoningContentParts, Summary: event.ReasoningSummaryParts,
				Signature: event.ReasoningSignature, Redacted: event.ReasoningRedacted}, itemStatus(event.Incomplete))

			return writeEvent(w, "response.output_item.done", ReasoningOutputItemDoneEvent{
				Type:           "response.output_item.done",
				SequenceNumber: nextSeq(),
				OutputIndex:    event.OutputIndex,
				Item:           item,
			})

		case StreamEventOutputItemDone:
			content := []OutputContent{}
			if event.Text != "" || event.TextPresent {
				content = append(content, OutputContent{
					Type:        "output_text",
					Text:        event.Text,
					Annotations: webAnnotations(event.Text, webSources),
					Logprobs:    []any{},
				})
			}
			if event.RefusalText != "" {
				content = append(content, OutputContent{
					Type: "refusal",
					Text: event.RefusalText,
				})
			}
			if event.RefusalFirst && len(content) == 2 {
				content[0], content[1] = content[1], content[0]
			}

			return writeEvent(w, "response.output_item.done", OutputItemDoneEvent{
				Type:           "response.output_item.done",
				SequenceNumber: nextSeq(),
				OutputIndex:    event.OutputIndex,
				Item: &OutputItem{
					ID:      ids.get(event.MessageIndex, event.MessageID),
					Type:    "message",
					Status:  itemStatus(event.Incomplete),
					Content: content,
					Phase:   outputPhase(string(event.MessagePhase)),
					Role:    MessageRoleAssistant,
				},
			})

		case StreamEventResponseCompleted:
			now := time.Now().Unix()
			response := &Response{
				ID:          responseID,
				CreatedAt:   createdAt,
				CompletedAt: &now,
				Status:      "completed",
				Model:       responseModel(event.Completion, req.Model),
				Output:      streamResponseOutputs(event, &ids, "completed", outputOpts),
				Usage:       responseUsage(event.Completion.Usage),
			}
			responseDefaults(response, req, event.Completion)

			return writeEvent(w, "response.completed", ResponseCompletedEvent{
				Type:           "response.completed",
				SequenceNumber: nextSeq(),
				Response:       response,
			})

		case StreamEventResponseIncomplete:
			response := &Response{
				ID:        responseID,
				CreatedAt: createdAt,
				Status:    "incomplete",
				Model:     responseModel(event.Completion, req.Model),
				Output:    streamResponseOutputs(event, &ids, "incomplete", outputOpts),
				Usage:     responseUsage(event.Completion.Usage),
			}
			if contentFiltered(event.Completion) {
				response.IncompleteDetails = &IncompleteDetails{Reason: "content_filter"}
			}
			responseDefaults(response, req, event.Completion)

			return writeEvent(w, "response.incomplete", ResponseIncompleteEvent{
				Type:           "response.incomplete",
				SequenceNumber: nextSeq(),
				Response:       response,
			})

		case StreamEventResponseError:
			shared.WriteSSERetry(w, event.Error)

			code := shared.ErrorCodeFromError(event.Error)
			if code == "" {
				code = shared.ErrorTypeFromError(event.Error)
			}

			return writeEvent(w, "error", ResponseErrorEvent{
				Type:           "error",
				SequenceNumber: nextSeq(),
				Code:           &code,
				Message:        event.Error.Error(),
			})

		case StreamEventResponseFailed:
			failResp := &Response{
				ID:        responseID,
				CreatedAt: createdAt,
				Status:    "failed",
				Model:     responseModel(event.Completion, req.Model),
				Output:    streamResponseOutputs(event, &ids, "failed", outputOpts),
				Error: &ResponseError{
					Code:    responseErrorCode(event.Error),
					Message: event.Error.Error(),
				},
			}
			if event.Completion != nil {
				failResp.Usage = responseUsage(event.Completion.Usage)
			}
			responseDefaults(failResp, req, event.Completion)
			if retry := provider.RetryAfterHeaderValue(provider.RetryAfterFromError(event.Error)); retry != "" {
				failResp.Error.Headers = map[string]string{"Retry-After": retry}
			}

			return writeEvent(w, "response.failed", ResponseFailedEvent{
				Type:           "response.failed",
				SequenceNumber: nextSeq(),
				Response:       failResp,
			})
		}

		return nil
	})

	accumulator.ReasoningAsSummary = outputOpts.IncludeSummary
	accumulator.encryptedReasoningOnly = !outputOpts.IncludeReasoningParts

	failed := false

	// Iterate over completions from the provider
	for completion, err := range completer.Complete(ctx, messages, options) {
		if err != nil {
			if !headersSent {
				writeError(w, http.StatusBadGateway, err)
				return
			}

			accumulator.Error(err)
			failed = true
			break
		}

		sendHeaders()

		if err := accumulator.Add(*completion); err != nil {
			accumulator.Error(err)
			failed = true
			break
		}
	}

	sendHeaders()

	// Emit final events
	if !failed {
		if err := outputOpts.finish(accumulator); err != nil {
			accumulator.Error(err)
		}
	}

	http.NewResponseController(w).Flush()
}

func (h *Handler) handleResponsesComplete(w http.ResponseWriter, r *http.Request, req ResponsesRequest, completer provider.Completer, messages []provider.Message, options *provider.CompleteOptions) {
	outputOpts := responseOutputOptions{
		IncludeSources:        slices.Contains(req.Include, "web_search_call.action.sources"),
		IncludeSummary:        options.ReasoningOptions != nil && options.ReasoningOptions.IncludeSummary,
		IncludeReasoningParts: reasoningPartsRequested(req),
		Tools:                 requestTools(req.Tools, req.Input.Items),
	}
	var terminal StreamEvent
	acc := NewStreamingAccumulator(func(event StreamEvent) error {
		switch event.Type {
		case StreamEventResponseCompleted, StreamEventResponseIncomplete, StreamEventResponseFailed:
			terminal = event
		}
		return nil
	})
	acc.ReasoningAsSummary = outputOpts.IncludeSummary
	acc.encryptedReasoningOnly = !outputOpts.IncludeReasoningParts
	for c, err := range completer.Complete(r.Context(), messages, options) {
		if err == nil {
			err = acc.Add(*c)
		}
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
	}
	if err := outputOpts.finish(acc); err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	completion := terminal.Completion

	responseID := "resp_" + uuid.NewString()

	now := time.Now().Unix()

	status := responseStatus(completion.Status)
	var incompleteDetails *IncompleteDetails
	if contentFiltered(completion) {
		status = "incomplete"
		incompleteDetails = &IncompleteDetails{Reason: "content_filter"}
	}

	result := Response{
		ID:                responseID,
		CreatedAt:         now,
		Status:            status,
		IncompleteDetails: incompleteDetails,
		Model:             responseModel(completion, req.Model),
		Output:            streamResponseOutputs(terminal, new(messageIDs), status, outputOpts),
		Usage:             responseUsage(completion.Usage),
	}

	if result.Status == "completed" {
		result.CompletedAt = &now
	}

	if result.Status == "failed" {
		result.Error = &ResponseError{Code: "server_error", Message: shared.CompletionFailure(completion).Error()}
	}

	responseDefaults(&result, req, completion)

	writeJson(w, result)
}
