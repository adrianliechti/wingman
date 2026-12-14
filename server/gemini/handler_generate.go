package gemini

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"

	"github.com/adrianliechti/wingman/pkg/policy"
	"github.com/adrianliechti/wingman/pkg/provider"
)

func (h *Handler) handleGenerateContent(w http.ResponseWriter, r *http.Request) {
	model := r.PathValue("model")

	completer, messages, options, err := h.parseGenerateRequest(r)

	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	acc := provider.CompletionAccumulator{}

	for completion, err := range completer.Complete(r.Context(), messages, options) {
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}

		acc.Add(*completion)
	}

	completion := acc.Result()

	result := GenerateContentResponse{
		ResponseId:   generateResponseID(),
		ModelVersion: completion.Model,
	}

	if result.ModelVersion == "" {
		result.ModelVersion = model
	}

	result.UsageMetadata = withTier(toUsageMetadata(completion.Usage), completion.Tier)
	if result.UsageMetadata != nil && result.UsageMetadata.Tier != "" {
		w.Header().Set("X-Gemini-Service-Tier", result.UsageMetadata.Tier)
	}

	result.Candidates = []*Candidate{toCandidate(completion.Message.Content, toFinishReason(completion), options.Tools...)}

	writeJson(w, result)
}

func (h *Handler) handleStreamGenerateContent(w http.ResponseWriter, r *http.Request) {
	model := r.PathValue("model")

	completer, messages, options, err := h.parseGenerateRequest(r)

	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	// The genai SDK always uses ?alt=sse for streaming
	// We support both SSE and JSON array formats for compatibility
	useSSE := r.URL.Query().Get("alt") == "sse"

	headersSent := false
	defer func() {
		// The error response is an array element too. Close the array on every
		// exit after streaming starts, including upstream and write failures.
		if headersSent && !useSSE {
			w.Write([]byte("]"))
		}
	}()

	sendHeaders := func() {
		if headersSent {
			return
		}
		// Headers must be set before the first body write — once Write
		// runs, WriteHeader is implicitly called and later Header() edits
		// are silently dropped.
		if useSSE {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")

		if !useSSE {
			w.Write([]byte("["))
		}
		headersSent = true
	}

	responseID := generateResponseID()
	firstChunk := true

	accumulator := NewStreamingAccumulator(responseID, model, func(response GenerateContentResponse) error {
		err := writeStreamChunk(w, response, useSSE, firstChunk)
		firstChunk = false
		return err
	})

	accumulator.tools = options.Tools
	for completion, err := range completer.Complete(r.Context(), messages, options) {
		if err != nil {
			if !headersSent {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			accumulator.Error(err)
			return
		}

		if !headersSent {
			if metadata := withTier(nil, completion.Tier); metadata != nil {
				w.Header().Set("X-Gemini-Service-Tier", metadata.Tier)
			}
		}
		sendHeaders()

		if err := accumulator.Add(*completion); err != nil {
			accumulator.Error(err)
			return
		}
	}

	sendHeaders()

	// Emit final chunk with finish reason
	if err := accumulator.Complete(); err != nil {
		accumulator.Error(err)
		return
	}
}

func (h *Handler) parseGenerateRequest(r *http.Request) (provider.Completer, []provider.Message, *provider.CompleteOptions, error) {
	model := r.PathValue("model")

	var req GenerateContentRequest
	if err := decodeRequest(r.Body, &req); err != nil {
		return nil, nil, nil, err
	}

	if cfg := req.GenerationConfig; cfg != nil && cfg.CandidateCount != nil && *cfg.CandidateCount != 1 {
		return nil, nil, nil, errors.New("candidateCount must be 1")
	}

	completer, err := h.Completer(model)
	if err != nil {
		return nil, nil, nil, modelNotFound(r, model)
	}

	if err := h.Policy.Verify(r.Context(), policy.ResourceModel, model, policy.ActionAccess); err != nil {
		return nil, nil, nil, modelNotFound(r, model)
	}

	messages, err := toMessages(req.SystemInstruction, req.Contents)
	if err != nil {
		return nil, nil, nil, err
	}

	// VALIDATED lets the model choose between a function call and natural
	// language (like AUTO) but enforces the declared schemas — the same thing
	// OpenAI's strict function tools do.
	var fcc *FunctionCallingConfig
	if req.ToolConfig != nil {
		fcc = req.ToolConfig.FunctionCallingConfig
	}
	strict := fcc != nil && fcc.Mode == "VALIDATED"

	tools, err := requestTools(req.Tools, strict)
	if err != nil {
		return nil, nil, nil, err
	}
	options := &provider.CompleteOptions{
		Tools: tools,
		Tier:  parseTier(req.Tier),
	}

	if err := h.configureWeb(r.Context(), req.Tools, options, messages); err != nil {
		return nil, nil, nil, err
	}
	if fcc != nil {
		toolOptions := &provider.ToolOptions{
			Allowed: fcc.AllowedFunctionNames,
		}
		switch fcc.Mode {
		case "AUTO", "VALIDATED":
			toolOptions.Choice = provider.ToolChoiceAuto
		case "ANY":
			toolOptions.Choice = provider.ToolChoiceAny
		case "NONE":
			toolOptions.Choice = provider.ToolChoiceNone
		}
		if toolOptions.Choice != "" || len(toolOptions.Allowed) > 0 {
			options.ToolOptions = toolOptions
		}
	}

	if req.GenerationConfig != nil {
		if len(req.GenerationConfig.ResponseModalities) > 0 {
			options.OutputOptions = &provider.OutputOptions{}
			for _, m := range req.GenerationConfig.ResponseModalities {
				options.OutputOptions.Modalities = append(options.OutputOptions.Modalities, provider.OutputModality(strings.ToLower(m)))
			}
		}
		options.Stop = req.GenerationConfig.StopSequences
		options.MaxTokens = req.GenerationConfig.MaxOutputTokens

		// Structured output via responseJsonSchema (JSON Schema) or
		// responseSchema (Gemini's OpenAPI dialect). Gemini enforces the
		// schema, so backends are asked for their strict mode; each adapter
		// rewrites optional properties into that mode's dialect.
		strict := true

		if req.GenerationConfig.ResponseJsonSchema != nil {
			if properties, ok := req.GenerationConfig.ResponseJsonSchema.(map[string]any); ok {
				options.Schema = &provider.Schema{
					Name:       "response",
					Strict:     &strict,
					Properties: properties,
				}
			}
		} else if req.GenerationConfig.ResponseSchema != nil {
			if properties, ok := req.GenerationConfig.ResponseSchema.(map[string]any); ok {
				options.Schema = &provider.Schema{
					Name:       "response",
					Strict:     &strict,
					Properties: normalizeResponseSchema(properties),
				}
			}
		} else if strings.EqualFold(req.GenerationConfig.ResponseMimeType, "application/json") {
			// JSON mode without a schema
			options.Schema = &provider.Schema{
				Name: "json_object",
			}
		}
	}

	if req.GenerationConfig != nil && req.GenerationConfig.ThinkingConfig != nil {
		tc := req.GenerationConfig.ThinkingConfig

		// The model is asked to think when either includeThoughts is set, an
		// explicit thinkingLevel is provided, or a non-zero thinkingBudget is set.
		wantThinking := tc.IncludeThoughts || tc.ThinkingLevel != "" ||
			(tc.ThinkingBudget != nil && *tc.ThinkingBudget != 0)

		if tc.ThinkingBudget != nil && *tc.ThinkingBudget == 0 && tc.ThinkingLevel == "" && !tc.IncludeThoughts {
			options.ReasoningOptions = &provider.ReasoningOptions{
				Type: provider.ReasoningTypeDisabled,
			}
		} else if wantThinking {
			options.ReasoningOptions = &provider.ReasoningOptions{
				Type: provider.ReasoningTypeAdaptive,

				IncludeSummary:   tc.IncludeThoughts,
				IncludeSignature: true,
			}

			switch strings.TrimPrefix(strings.ToLower(tc.ThinkingLevel), "thinking_level_") {
			case "minimal":
				options.ReasoningOptions.Effort = provider.EffortMinimal
			case "low":
				options.ReasoningOptions.Effort = provider.EffortLow
			case "medium":
				options.ReasoningOptions.Effort = provider.EffortMedium
			case "high":
				options.ReasoningOptions.Effort = provider.EffortHigh
			case "xhigh":
				options.ReasoningOptions.Effort = provider.EffortXHigh
			default:
				if tc.ThinkingBudget != nil && *tc.ThinkingBudget == 0 {
					options.ReasoningOptions.Type = provider.ReasoningTypeDisabled
				} else {
					options.ReasoningOptions.Effort = provider.EffortFromBudget(tc.ThinkingBudget)
				}
			}
		}
	}

	return completer, messages, options, nil
}

func writeStreamChunk(w http.ResponseWriter, response GenerateContentResponse, useSSE, firstChunk bool) error {
	data, err := json.Marshal(response)
	if err != nil {
		return err
	}

	if useSSE {
		// SSE format: data: {json}\n\n
		if _, err := w.Write([]byte("data: ")); err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		if _, err := w.Write([]byte("\n\n")); err != nil {
			return err
		}
	} else {
		// JSON array format: [{...},\n{...}]
		if !firstChunk {
			if _, err := w.Write([]byte(",\n")); err != nil {
				return err
			}
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
	}

	return http.NewResponseController(w).Flush()
}

// modelNotFound is Gemini's 404 for an unknown or inaccessible model.
func modelNotFound(r *http.Request, model string) error {
	version, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	return &provider.ProviderError{
		Kind:    provider.ErrorKindNotFound,
		Message: "models/" + model + " is not found for API version " + version + ", or is not supported for generateContent.",
	}
}
