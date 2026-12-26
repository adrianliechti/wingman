package anthropic

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

func sseEvent(eventType, data string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, data)
}

// TestCompleterStreaming verifies the Anthropic SSE stream is converted into
// provider completions: thinking, redacted thinking, text, an empty tool_use
// input normalized to "{}", and final usage.
func TestCompleterStreaming(t *testing.T) {
	events := []string{
		sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":25,"output_tokens":1}}}`),
		sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me think"}}`),
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG_1"}}`),
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sseEvent("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"BLOB"}}`),
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":1}`),
		sseEvent("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`),
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"hello"}}`),
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":2}`),
		sseEvent("content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_time","input":{}}}`),
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":3}`),
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":12}}`),
		sseEvent("message_stop", `{"type":"message_stop"}`),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if version := r.Header.Get("anthropic-version"); version != "2026-10-21" {
			t.Errorf("anthropic-version = %q", version)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("X-Api-Key") != "" {
			t.Error("expected bearer authentication without X-Api-Key")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			w.Write([]byte(e))
		}
	}))
	defer server.Close()

	completer, err := NewCompleter(server.URL, "claude-test", WithToken("test-key"))
	if err != nil {
		t.Fatalf("new completer: %v", err)
	}

	acc := provider.CompletionAccumulator{}

	for completion, err := range completer.Complete(t.Context(), []provider.Message{provider.UserMessage("hi")}, nil) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		acc.Add(*completion)
	}

	result := acc.Result()
	if result.Message == nil {
		t.Fatal("expected message")
	}

	var reasonings []provider.Reasoning
	for _, c := range result.Message.Content {
		if c.Reasoning != nil {
			reasonings = append(reasonings, *c.Reasoning)
		}
	}

	if len(reasonings) != 2 {
		t.Fatalf("expected 2 reasoning entries, got %d: %+v", len(reasonings), reasonings)
	}
	if reasonings[0].Text() != "let me think" || reasonings[0].Signature != "SIG_1" || reasonings[0].Redacted {
		t.Errorf("thinking: %+v", reasonings[0])
	}
	if reasonings[1].Signature != "BLOB" || !reasonings[1].Redacted {
		t.Errorf("redacted thinking: %+v", reasonings[1])
	}

	if text := result.Message.Text(); text != "hello" {
		t.Errorf("text: got %q", text)
	}

	calls := result.Message.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(calls))
	}
	if calls[0].ID != "toolu_1" || calls[0].Name != "get_time" || calls[0].Arguments != "{}" {
		t.Errorf("tool call: %+v", calls[0])
	}

	if result.Usage == nil || result.Usage.InputTokens != 25 || result.Usage.OutputTokens != 12 {
		t.Errorf("usage: %+v", result.Usage)
	}
}

func requestBody(t *testing.T, completer *Completer, messages []provider.Message, options *provider.CompleteOptions) map[string]any {
	t.Helper()

	req, err := completer.convertMessageRequest(messages, options)
	if err != nil {
		t.Fatalf("convertMessageRequest: %v", err)
	}

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	return body
}

// TestConvertRequest_ToolResultsFirst verifies tool_result blocks precede
// other content in a user message (Anthropic rejects them elsewhere).
func TestConvertRequest_ToolResultsFirst(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-test")

	messages := []provider.Message{
		{
			Role: provider.MessageRoleUser,
			Content: []provider.Content{
				provider.TextContent("here is the result"),
				provider.ToolResultContent(provider.ToolResult{ID: "toolu_1", Parts: []provider.Part{{Text: "42"}}}),
			},
		},
	}

	body := requestBody(t, completer, messages, nil)

	msgs := body["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)

	if len(content) != 2 {
		t.Fatalf("expected 2 blocks, got %d", len(content))
	}

	first := content[0].(map[string]any)
	second := content[1].(map[string]any)

	if first["type"] != "tool_result" {
		t.Errorf("first block: got %v, want tool_result", first["type"])
	}
	if second["type"] != "text" {
		t.Errorf("second block: got %v, want text", second["type"])
	}
}

func TestConvertRequest_ToolResultError(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-test")

	messages := []provider.Message{
		{
			Role: provider.MessageRoleUser,
			Content: []provider.Content{
				provider.ToolResultContent(provider.ToolResult{
					ID:     "toolu_1",
					Status: provider.ToolResultFailed,
					Parts:  []provider.Part{{Text: "permission denied"}},
				}),
			},
		},
	}

	body := requestBody(t, completer, messages, nil)
	msgs := body["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	result := content[0].(map[string]any)

	if result["is_error"] != true {
		t.Fatalf("is_error: got %v, want true", result["is_error"])
	}
}

// TestConvertRequest_RedactedThinking verifies redacted reasoning round-trips
// as a redacted_thinking input block, not a thinking block with a bogus
// signature.
func TestConvertRequest_RedactedThinking(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-test")

	messages := []provider.Message{
		{
			Role: provider.MessageRoleAssistant,
			Content: []provider.Content{
				provider.ReasoningContent(provider.Reasoning{Content: provider.TextParts("step"), Signature: "SIG"}),
				provider.ReasoningContent(provider.Reasoning{Signature: "BLOB", Redacted: true}),
				provider.TextContent("answer"),
			},
		},
	}

	body := requestBody(t, completer, messages, nil)

	msgs := body["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)

	var types []string
	for _, c := range content {
		types = append(types, c.(map[string]any)["type"].(string))
	}

	want := []string{"thinking", "redacted_thinking", "text"}
	if !slices.Equal(types, want) {
		t.Fatalf("blocks: got %v, want %v", types, want)
	}

	redacted := content[1].(map[string]any)
	if redacted["data"] != "BLOB" {
		t.Errorf("data: got %v", redacted["data"])
	}
}

// TestConvertRequest_ThinkingOmittedByDefault verifies that without explicit
// reasoning options, thinking is left unset rather than forced off — so
// models that default to adaptive thinking when the field is omitted (e.g.
// Claude Sonnet 5) keep that default.
func TestConvertRequest_ThinkingOmittedByDefault(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-sonnet-5")

	body := requestBody(t, completer, []provider.Message{provider.UserMessage("hi")}, nil)

	if _, present := body["thinking"]; present {
		t.Errorf("expected thinking omitted, got %v", body["thinking"])
	}
}

func TestConvertRequest_MaxTokensZero(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-test")
	zero := 0

	body := requestBody(t, completer, []provider.Message{provider.UserMessage("warmup")}, &provider.CompleteOptions{
		MaxTokens: &zero,
	})

	if got, ok := body["max_tokens"].(float64); !ok || got != 0 {
		t.Fatalf("max_tokens: got %v, want 0", body["max_tokens"])
	}
}

// TestConvertRequest_ThinkingExplicitDisable verifies an explicit disable
// request is actually sent, instead of being silently dropped (which would
// leave adaptive-by-default models thinking anyway).
func TestConvertRequest_ThinkingExplicitDisable(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-sonnet-5")

	body := requestBody(t, completer, []provider.Message{provider.UserMessage("hi")}, &provider.CompleteOptions{
		ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeDisabled},
	})

	thinking, ok := body["thinking"].(map[string]any)
	if !ok {
		t.Fatal("expected thinking")
	}
	if thinking["type"] != "disabled" {
		t.Errorf("thinking type: got %v, want disabled", thinking["type"])
	}
}

// TestConvertRequest_ThinkingExplicitDisableAlwaysThinkingModel verifies
// always-thinking models (which reject an explicit `disabled`) omit the
// field instead of sending a value the API would 400 on.
func TestConvertRequest_ThinkingExplicitDisableAlwaysThinkingModel(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-fable-5")

	body := requestBody(t, completer, []provider.Message{provider.UserMessage("hi")}, &provider.CompleteOptions{
		ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeDisabled},
	})

	if _, present := body["thinking"]; present {
		t.Errorf("expected thinking omitted, got %v", body["thinking"])
	}
}

// TestConvertRequest_DisabledThinkingCapsEffort verifies models that reject
// an explicit disable at effort xhigh/max (Claude Opus 5) get the effort
// capped to high instead of failing the whole request.
func TestConvertRequest_DisabledThinkingCapsEffort(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-opus-5")

	body := requestBody(t, completer, []provider.Message{provider.UserMessage("hi")}, &provider.CompleteOptions{
		ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeDisabled, Effort: provider.EffortXHigh},
	})

	thinking, ok := body["thinking"].(map[string]any)
	if !ok || thinking["type"] != "disabled" {
		t.Fatalf("thinking: got %v, want disabled", body["thinking"])
	}

	config, _ := body["output_config"].(map[string]any)
	if config["effort"] != "high" {
		t.Errorf("effort: got %v, want high", config["effort"])
	}
}

// TestConvertRequest_DisabledThinkingSendsBetweenTools verifies Claude Sonnet
// 5.5, which rejects an explicit disable, gets its lowest setting instead,
// with the effort capped at high.
func TestConvertRequest_DisabledThinkingSendsBetweenTools(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-sonnet-5-5")

	body := requestBody(t, completer, []provider.Message{provider.UserMessage("hi")}, &provider.CompleteOptions{
		ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeDisabled, Effort: provider.EffortMax},
	})

	thinking, _ := body["thinking"].(map[string]any)
	if thinking["type"] != "between_tools" || len(thinking) != 1 {
		t.Fatalf("thinking: got %v, want between_tools", body["thinking"])
	}

	config, _ := body["output_config"].(map[string]any)
	if config["effort"] != "high" {
		t.Errorf("effort: got %v, want high", config["effort"])
	}
}

// TestConvertRequest_ProgressUpdates verifies display "updates" is sent with
// its beta on models that write progress notes.
func TestConvertRequest_ProgressUpdates(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-fable-5-1")

	req, err := completer.convertMessageRequest([]provider.Message{provider.UserMessage("hi")}, &provider.CompleteOptions{
		ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive, IncludeUpdates: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := req.Thinking.OfAdaptive; got == nil || got.Display != anthropic.BetaThinkingConfigAdaptiveDisplayUpdates {
		t.Fatalf("thinking: got %+v, want adaptive with updates", req.Thinking)
	}
	if !slices.Contains(req.Betas, anthropic.AnthropicBetaThinkingDisplayUpdates2026_08_18) {
		t.Errorf("betas: got %v, want the display-updates beta", req.Betas)
	}
}

// TestConvertRequest_ForcedToolDisablesThinkingAndCapsEffort verifies the
// forced tool_choice path — which disables thinking after effort is already
// set — also gets the Claude Opus 5 effort cap applied.
func TestConvertRequest_ForcedToolDisablesThinkingAndCapsEffort(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-opus-5")

	body := requestBody(t, completer, []provider.Message{provider.UserMessage("hi")}, &provider.CompleteOptions{
		ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive, Effort: provider.EffortXHigh},
		ToolOptions:      &provider.ToolOptions{Choice: provider.ToolChoiceAny},
	})

	thinking, _ := body["thinking"].(map[string]any)
	if thinking["type"] != "disabled" {
		t.Fatalf("thinking: got %v, want disabled", body["thinking"])
	}

	config, _ := body["output_config"].(map[string]any)
	if config["effort"] != "high" {
		t.Errorf("effort: got %v, want high", config["effort"])
	}
}

func TestConvertRequest_UnsupportedForcedToolChoiceIsRejected(t *testing.T) {
	for _, tc := range []struct {
		name    string
		model   string
		allowed []string
	}{
		{name: "any", model: "claude-fable-5-1"},
		{name: "named tool", model: "claude-mythos-5-1", allowed: []string{"get_weather"}},
		{name: "fable 5.2", model: "claude-fable-5-2"},
		{name: "mythos 5.2 named tool", model: "claude-mythos-5-2", allowed: []string{"get_weather"}},
		{name: "opus 5.5", model: "claude-opus-5-5"},
		{name: "sonnet 5.5", model: "claude-sonnet-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completer, _ := NewCompleter("http://localhost", tc.model)

			_, err := completer.convertMessageRequest([]provider.Message{provider.UserMessage("hi")}, &provider.CompleteOptions{
				ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive},
				Tools: []provider.Tool{{
					Name:       "get_weather",
					Parameters: map[string]any{"type": "object"},
				}},
				ToolOptions: &provider.ToolOptions{Choice: provider.ToolChoiceAny, Allowed: tc.allowed},
			})

			if err == nil || !strings.Contains(err.Error(), "does not support forced tool_choice") {
				t.Fatalf("unsupported forced tool choice must be rejected: %v", err)
			}
		})
	}
}

// TestConvertRequest_UnsignedToolHistoryKeepsThinking verifies adaptive
// thinking stays on when the last assistant message carries tool calls
// without a signed thinking block (e.g. signatures stripped for portability).
// The unsigned reasoning is not replayed, adaptive thinking accepts a tool
// turn without a thinking block, and a stable thinking parameter keeps the
// prompt cache prefix intact across turns.
func TestConvertRequest_UnsignedToolHistoryKeepsThinking(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-opus-5")

	options := &provider.CompleteOptions{
		ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive},
	}

	stripped := []provider.Message{
		provider.UserMessage("list files"),
		{
			Role: provider.MessageRoleAssistant,
			Content: []provider.Content{
				provider.ReasoningContent(provider.Reasoning{Content: provider.TextParts("unsigned thought")}),
				provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "ls", Arguments: "{}"}),
			},
		},
		{
			Role: provider.MessageRoleUser,
			Content: []provider.Content{
				provider.ToolResultContent(provider.ToolResult{ID: "call_1", Parts: []provider.Part{{Text: "main.go"}}}),
			},
		},
	}

	body := requestBody(t, completer, stripped, options)

	thinking, _ := body["thinking"].(map[string]any)
	if thinking["type"] != "adaptive" {
		t.Fatalf("thinking: got %v, want adaptive", body["thinking"])
	}

	signed := append([]provider.Message{}, stripped...)
	signed[1] = provider.Message{
		Role: provider.MessageRoleAssistant,
		Content: []provider.Content{
			provider.ReasoningContent(provider.Reasoning{Content: provider.TextParts("thought"), Signature: "SIG"}),
			provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "ls", Arguments: "{}"}),
		},
	}

	body = requestBody(t, completer, signed, options)

	thinking, _ = body["thinking"].(map[string]any)
	if thinking["type"] != "adaptive" {
		t.Fatalf("signed history thinking: got %v, want adaptive", body["thinking"])
	}

	noTools := []provider.Message{
		provider.UserMessage("hi"),
		{
			Role:    provider.MessageRoleAssistant,
			Content: []provider.Content{provider.TextContent("hello")},
		},
		provider.UserMessage("continue"),
	}

	body = requestBody(t, completer, noTools, options)

	thinking, _ = body["thinking"].(map[string]any)
	if thinking["type"] != "adaptive" {
		t.Fatalf("text-only history thinking: got %v, want adaptive", body["thinking"])
	}
}

// TestConvertRequest_ToolIDsSanitized verifies foreign tool ids — Gemini
// signature composites ("id::name::sig") or cross-provider shapes like
// "functions.Bash:0" — are normalized to Anthropic's ^[a-zA-Z0-9_-]+$ rule,
// consistently on tool_use and tool_result.
func TestConvertRequest_ToolIDsSanitized(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-test")
	longID := strings.Repeat("x", 129)

	messages := []provider.Message{
		provider.UserMessage("go"),
		{
			Role: provider.MessageRoleAssistant,
			Content: []provider.Content{
				provider.ToolCallContent(provider.ToolCall{ID: "call_1::get_weather::c2ln", Name: "get_weather", Arguments: "{}"}),
				provider.ToolCallContent(provider.ToolCall{ID: "functions.Bash:0", Name: "bash", Arguments: "{}"}),
				provider.ToolCallContent(provider.ToolCall{ID: longID, Name: "long", Arguments: "{}"}),
			},
		},
		{
			Role: provider.MessageRoleUser,
			Content: []provider.Content{
				provider.ToolResultContent(provider.ToolResult{ID: "call_1::get_weather::c2ln", Parts: []provider.Part{{Text: "sunny"}}}),
				provider.ToolResultContent(provider.ToolResult{ID: "functions.Bash:0", Parts: []provider.Part{{Text: "ok"}}}),
				provider.ToolResultContent(provider.ToolResult{ID: longID, Parts: []provider.Part{{Text: "ok"}}}),
			},
		},
	}

	body := requestBody(t, completer, messages, nil)

	var useIDs, resultIDs []string
	for _, msg := range body["messages"].([]any) {
		for _, block := range msg.(map[string]any)["content"].([]any) {
			b := block.(map[string]any)
			switch b["type"] {
			case "tool_use":
				useIDs = append(useIDs, b["id"].(string))
			case "tool_result":
				resultIDs = append(resultIDs, b["tool_use_id"].(string))
			}
		}
	}

	want := []string{"call_1", "functions_Bash_0", strings.Repeat("x", 128)}
	if !slices.Equal(useIDs, want) {
		t.Fatalf("tool_use ids: got %v, want %v", useIDs, want)
	}
	if !slices.Equal(resultIDs, want) {
		t.Fatalf("tool_result ids: got %v, want %v", resultIDs, want)
	}
}

// TestConvertRequest_AssistantTrailingWhitespaceTrimmed pins that assistant
// text is right-trimmed on replay: Anthropic rejects a final assistant
// message (prefill) whose text ends with trailing whitespace.
func TestConvertRequest_AssistantTrailingWhitespaceTrimmed(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-test")

	messages := []provider.Message{
		provider.UserMessage("write a poem"),
		{
			Role:    provider.MessageRoleAssistant,
			Content: []provider.Content{provider.TextContent("Roses are red,\n")},
		},
	}

	body := requestBody(t, completer, messages, nil)

	msgs := body["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
	final := last[len(last)-1].(map[string]any)
	if final["text"] != "Roses are red," {
		t.Errorf("prefill text: got %q", final["text"])
	}
}

func TestConvertRequest_OmitsSamplingParameters(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5", "claude-opus-4-6"} {
		t.Run(model, func(t *testing.T) {
			completer, _ := NewCompleter("http://localhost", model)
			body := requestBody(t, completer, []provider.Message{provider.UserMessage("hi")}, nil)
			for _, field := range []string{"temperature", "top_p", "top_k"} {
				if _, present := body[field]; present {
					t.Errorf("request unexpectedly includes %s", field)
				}
			}
		})
	}
}

// TestConvertRequest_CompactionDefaultTrigger verifies compaction without a
// threshold omits the trigger so the upstream default applies.
func TestConvertRequest_CompactionDefaultTrigger(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-test")

	messages := []provider.Message{provider.UserMessage("hi")}

	body := requestBody(t, completer, messages, &provider.CompleteOptions{
		CompactionOptions: &provider.CompactionOptions{},
	})

	cm, ok := body["context_management"].(map[string]any)
	if !ok {
		t.Fatal("expected context_management")
	}

	edits := cm["edits"].([]any)
	if len(edits) != 1 {
		t.Fatalf("expected 1 edit, got %d", len(edits))
	}

	edit := edits[0].(map[string]any)
	if edit["type"] != "compact_20260112" {
		t.Errorf("edit type: got %v", edit["type"])
	}
	if _, present := edit["trigger"]; present {
		t.Errorf("expected trigger omitted, got %v", edit["trigger"])
	}
}

func TestConvertRequest_CompactionExplicitTrigger(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-test")

	messages := []provider.Message{provider.UserMessage("hi")}

	body := requestBody(t, completer, messages, &provider.CompleteOptions{
		CompactionOptions: &provider.CompactionOptions{Threshold: 50000},
	})

	cm := body["context_management"].(map[string]any)
	edit := cm["edits"].([]any)[0].(map[string]any)

	trigger, ok := edit["trigger"].(map[string]any)
	if !ok {
		t.Fatal("expected trigger")
	}
	if trigger["value"] != float64(50000) {
		t.Errorf("trigger value: got %v", trigger["value"])
	}
}

// TestConvertRequest_SystemPlacement verifies a leading system message maps to
// the top-level system field and a mid-conversation one stays in messages.
func TestConvertRequest_SystemPlacement(t *testing.T) {
	completer, _ := NewCompleter("http://localhost", "claude-opus-5")

	messages := []provider.Message{
		provider.SystemMessage("be helpful"),
		provider.UserMessage("hi"),
		provider.SystemMessage("now be terse"),
	}

	body := requestBody(t, completer, messages, nil)

	system, ok := body["system"].([]any)
	if !ok || len(system) != 1 {
		t.Fatalf("expected 1 top-level system block, got %v", body["system"])
	}
	if system[0].(map[string]any)["text"] != "be helpful" {
		t.Errorf("system text: got %v", system[0])
	}

	msgs := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	if msgs[1].(map[string]any)["role"] != "system" {
		t.Errorf("expected mid-conversation system role, got %v", msgs[1].(map[string]any)["role"])
	}
}

// TestCompleterStreamingStopSequence verifies the matched stop sequence is
// surfaced on the completion.
func TestCompleterStreamingStopSequence(t *testing.T) {
	events := []string{
		sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`),
		sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`),
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"stop_sequence","stop_sequence":"END"},"usage":{"output_tokens":4}}`),
		sseEvent("message_stop", `{"type":"message_stop"}`),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			w.Write([]byte(e))
		}
	}))
	defer server.Close()

	completer, err := NewCompleter(server.URL, "claude-test")
	if err != nil {
		t.Fatalf("new completer: %v", err)
	}

	acc := provider.CompletionAccumulator{}

	for completion, err := range completer.Complete(t.Context(), []provider.Message{provider.UserMessage("hi")}, nil) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		acc.Add(*completion)
	}

	result := acc.Result()
	if result.StopSequence != "END" {
		t.Errorf("stop sequence: got %q, want END", result.StopSequence)
	}
	if result.StopReason != provider.StopReasonStopSequence {
		t.Errorf("stop reason: got %q, want %q", result.StopReason, provider.StopReasonStopSequence)
	}
	if result.Status != "" {
		t.Errorf("status: got %q, want empty", result.Status)
	}
}

func TestCompleterStreamingPreservesContextWindowStopReason(t *testing.T) {
	events := []string{
		sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`),
		sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`),
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"model_context_window_exceeded","stop_sequence":null},"usage":{"output_tokens":4}}`),
		sseEvent("message_stop", `{"type":"message_stop"}`),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			w.Write([]byte(e))
		}
	}))
	defer server.Close()

	completer, err := NewCompleter(server.URL, "claude-test")
	if err != nil {
		t.Fatalf("new completer: %v", err)
	}

	acc := provider.CompletionAccumulator{}
	for completion, err := range completer.Complete(t.Context(), []provider.Message{provider.UserMessage("hi")}, nil) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		acc.Add(*completion)
	}

	result := acc.Result()
	if result.StopReason != provider.StopReasonContextExceeded {
		t.Fatalf("stop reason: got %q, want %q", result.StopReason, provider.StopReasonContextExceeded)
	}
	if result.Status != provider.CompletionStatusIncomplete {
		t.Fatalf("status: got %q, want %q", result.Status, provider.CompletionStatusIncomplete)
	}
}

// TestCompleterStreamingToolArgs verifies streamed tool arguments are not
// polluted by the empty-input normalization.
func TestCompleterStreamingToolArgs(t *testing.T) {
	events := []string{
		sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`),
		sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`),
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`),
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"Bern\"}"}}`),
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":8}}`),
		sseEvent("message_stop", `{"type":"message_stop"}`),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			w.Write([]byte(e))
		}
	}))
	defer server.Close()

	completer, err := NewCompleter(server.URL, "claude-test")
	if err != nil {
		t.Fatalf("new completer: %v", err)
	}

	acc := provider.CompletionAccumulator{}

	for completion, err := range completer.Complete(t.Context(), []provider.Message{provider.UserMessage("hi")}, nil) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		acc.Add(*completion)
	}

	calls := acc.Result().Message.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(calls))
	}
	if calls[0].Arguments != `{"city":"Bern"}` {
		t.Errorf("arguments: got %q", calls[0].Arguments)
	}
}

// TestToUsage_CacheInclusiveInputTokens verifies the intermediate Usage uses a
// cache-inclusive InputTokens total. Anthropic reports input_tokens excluding
// cached tokens, so the mapping folds cache read/creation back into InputTokens
// while still exposing the cached subset in the cache fields.
func TestToUsage_CacheInclusiveInputTokens(t *testing.T) {
	usage := toUsage(anthropic.BetaUsage{
		InputTokens:              10,
		OutputTokens:             7,
		CacheReadInputTokens:     40,
		CacheCreationInputTokens: 50,
	})

	if usage == nil {
		t.Fatal("expected usage")
	}

	if usage.InputTokens != 100 {
		t.Errorf("InputTokens = %d, want 100 (10 fresh + 40 read + 50 creation)", usage.InputTokens)
	}
	if usage.OutputTokens != 7 {
		t.Errorf("OutputTokens = %d, want 7", usage.OutputTokens)
	}
	if usage.CacheReadInputTokens != 40 {
		t.Errorf("CacheReadInputTokens = %d, want 40", usage.CacheReadInputTokens)
	}
	if usage.CacheCreationInputTokens != 50 {
		t.Errorf("CacheCreationInputTokens = %d, want 50", usage.CacheCreationInputTokens)
	}

	if usage.CacheReadInputTokens+usage.CacheCreationInputTokens > usage.InputTokens {
		t.Errorf("cache tokens (%d+%d) exceed InputTokens (%d)",
			usage.CacheReadInputTokens, usage.CacheCreationInputTokens, usage.InputTokens)
	}
}

func TestToUsage_ZeroReturnsNil(t *testing.T) {
	if usage := toUsage(anthropic.BetaUsage{}); usage != nil {
		t.Fatalf("expected nil usage, got %+v", usage)
	}
}

func TestToUsageReasoningTokenPresence(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		known     bool
	}{
		{"missing breakdown", `{"input_tokens":10,"output_tokens":5}`, false},
		{"missing count", `{"output_tokens":5,"output_tokens_details":{}}`, false},
		{"null count", `{"output_tokens":5,"output_tokens_details":{"thinking_tokens":null}}`, false},
		{"measured zero", `{"output_tokens":5,"output_tokens_details":{"thinking_tokens":0}}`, true},
		{"all zero", `{"output_tokens_details":{"thinking_tokens":0}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw anthropic.BetaUsage
			if err := json.Unmarshal([]byte(tc.raw), &raw); err != nil {
				t.Fatal(err)
			}
			usage := toUsage(raw)
			if usage == nil || usage.HasReasoningTokens() != tc.known || tc.known && *usage.ReasoningTokens != 0 {
				t.Fatalf("usage = %+v, want known=%t", usage, tc.known)
			}
		})
	}
}

// Thinking tokens remain a subset of the reasoning-inclusive output total.
func TestToUsage_ReasoningTokens(t *testing.T) {
	usage := toUsage(anthropic.BetaUsage{
		InputTokens:         10,
		OutputTokens:        30,
		OutputTokensDetails: anthropic.BetaOutputTokensDetails{ThinkingTokens: 12},
	})

	if usage == nil {
		t.Fatal("expected usage")
	}
	if usage.OutputTokens != 30 {
		t.Errorf("OutputTokens = %d, want 30 (thinking-inclusive)", usage.OutputTokens)
	}
	if usage.ReasoningTokens == nil {
		t.Fatal("expected reasoning token count")
	}
	if *usage.ReasoningTokens != 12 {
		t.Errorf("ReasoningTokens = %d, want 12", *usage.ReasoningTokens)
	}
	if *usage.ReasoningTokens > usage.OutputTokens {
		t.Errorf("reasoning tokens (%d) exceed OutputTokens (%d)", *usage.ReasoningTokens, usage.OutputTokens)
	}
}

// A schema constrains the final text answer via output_config.format; the
// model can still call tools, and those tool_use blocks must surface as tool
// calls rather than being mistaken for structured text.
func TestCompleterSchemaKeepsToolCalls(t *testing.T) {
	events := []string{
		sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":25,"output_tokens":1}}}`),
		sseEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`),
		sseEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"location\":\"London\"}"}}`),
		sseEvent("content_block_stop", `{"type":"content_block_stop","index":0}`),
		sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":12}}`),
		sseEvent("message_stop", `{"type":"message_stop"}`),
	}

	var body map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.UnmarshalRead(r.Body, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			w.Write([]byte(e))
		}
	}))
	defer server.Close()

	completer, err := NewCompleter(server.URL, "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("new completer: %v", err)
	}

	options := &provider.CompleteOptions{
		Tools: []provider.Tool{{
			Name:       "get_weather",
			Parameters: map[string]any{"type": "object", "properties": map[string]any{"location": map[string]any{"type": "string"}}},
		}},
		Schema: &provider.Schema{
			Name:       "report",
			Properties: map[string]any{"type": "object", "properties": map[string]any{"summary": map[string]any{"type": "string"}}},
		},
	}

	acc := provider.CompletionAccumulator{}

	for completion, err := range completer.Complete(t.Context(), []provider.Message{provider.UserMessage("weather?")}, options) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		acc.Add(*completion)
	}

	result := acc.Result()

	calls := result.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "get_weather" || calls[0].Arguments != `{"location":"London"}` {
		t.Fatalf("expected the tool call to survive, got calls=%+v text=%q", calls, result.Message.Text())
	}

	if text := result.Message.Text(); text != "" {
		t.Errorf("tool input leaked into text: %q", text)
	}

	if _, ok := body["output_config"].(map[string]any)["format"]; !ok {
		t.Error("output_config.format not sent")
	}
	if tools, _ := body["tools"].([]any); len(tools) != 1 {
		t.Errorf("tools not sent: %v", body["tools"])
	}
}

// Schema-less JSON mode has no native equivalent; it is emulated with a
// system instruction so the answer parses without markdown fences.
func TestCompleterJSONModeInstruction(t *testing.T) {
	var body map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.UnmarshalRead(r.Body, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`)))
		w.Write([]byte(sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)))
		w.Write([]byte(sseEvent("message_stop", `{"type":"message_stop"}`)))
	}))
	defer server.Close()

	completer, _ := NewCompleter(server.URL, "claude-sonnet-4-6")

	options := &provider.CompleteOptions{Schema: &provider.Schema{Name: "json_object"}}

	for _, err := range completer.Complete(t.Context(), []provider.Message{provider.SystemMessage("Be brief."), provider.UserMessage("hi")}, options) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
	}

	if _, ok := body["output_config"]; ok {
		t.Errorf("json_object must not produce an output_config: %v", body["output_config"])
	}

	system, _ := body["system"].([]any)
	if len(system) != 2 {
		t.Fatalf("expected the client system prompt plus the JSON instruction, got %v", body["system"])
	}
	if text, _ := system[1].(map[string]any)["text"].(string); !strings.Contains(text, "JSON") {
		t.Errorf("JSON instruction missing: %v", system[1])
	}
}

// Responses-style clients replay the visible thinking as a summary part.
// The thinking block must carry that text — it is what the signature covers.
func TestCompleterReplaysSummaryAsThinking(t *testing.T) {
	var body map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.UnmarshalRead(r.Body, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`)))
		w.Write([]byte(sseEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)))
		w.Write([]byte(sseEvent("message_stop", `{"type":"message_stop"}`)))
	}))
	defer server.Close()

	completer, _ := NewCompleter(server.URL, "claude-sonnet-4-6")

	messages := []provider.Message{
		provider.UserMessage("hi"),
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{
			provider.ReasoningContent(provider.Reasoning{ID: "rs_1", Summary: provider.TextParts("summarized thought"), Signature: "SIG"}),
			provider.ToolCallContent(provider.ToolCall{ID: "t1", Name: "f", Arguments: "{}"}),
		}},
		provider.ToolMessage("t1", "ok"),
	}

	options := &provider.CompleteOptions{ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive, IncludeSummary: true}}

	for _, err := range completer.Complete(t.Context(), messages, options) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
	}

	msgs, _ := body["messages"].([]any)
	assistant, _ := msgs[1].(map[string]any)
	blocks, _ := assistant["content"].([]any)
	thinking, _ := blocks[0].(map[string]any)

	if thinking["type"] != "thinking" || thinking["thinking"] != "summarized thought" || thinking["signature"] != "SIG" {
		t.Fatalf("thinking block: %v", thinking)
	}
}

// TestProgressNotesReturnedAsSummary verifies thinking text is labeled as a
// summary only when the request can return nothing but progress notes.
func TestProgressNotesReturnedAsSummary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     string
		reasoning *provider.ReasoningOptions
		want      bool
	}{
		{"updates", "claude-sonnet-5-5", &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive, IncludeUpdates: true}, true},
		{"between tools", "claude-sonnet-5-5", &provider.ReasoningOptions{Type: provider.ReasoningTypeDisabled, IncludeUpdates: true}, true},
		{"summarized", "claude-sonnet-5-5", &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive, IncludeSummary: true}, false},
		{"raw thinking", "claude-3-7-sonnet", &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive, IncludeUpdates: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completer, _ := NewCompleter("http://localhost", tc.model)
			req, err := completer.convertMessageRequest([]provider.Message{provider.UserMessage("hi")}, &provider.CompleteOptions{ReasoningOptions: tc.reasoning})
			if err != nil {
				t.Fatal(err)
			}
			if got := progressNotes(req.Thinking); got != tc.want {
				t.Fatalf("progressNotes = %v, want %v", got, tc.want)
			}
			r := thinkingReasoning("note", "sig", tc.want)
			if tc.want && (r.SummaryText() != "note" || r.Text() != "") || !tc.want && r.Text() != "note" {
				t.Errorf("reasoning = %+v", r)
			}
		})
	}
}

// messageLayout renders converted messages as "role:text", with the effort of
// an output configuration update and "~" for a turn-scoped message.
func messageLayout(t *testing.T, body map[string]any) []string {
	t.Helper()

	var layout []string
	for _, raw := range body["messages"].([]any) {
		message := raw.(map[string]any)
		entry := message["role"].(string)
		if config, ok := message["output_config"].(map[string]any); ok {
			entry += "[" + config["effort"].(string) + "]"
		}
		if message["clear_at"] != nil {
			entry += "~"
		}
		for _, block := range message["content"].([]any) {
			block := block.(map[string]any)
			if text, ok := block["text"].(string); ok {
				entry += ":" + text
			} else {
				entry += ":" + block["type"].(string)
			}
		}
		layout = append(layout, entry)
	}
	return layout
}

// Claude accepts system text only after a user turn and before an assistant
// turn or the end. Clients such as Codex send it ahead of the user messages.
func TestConvertRequest_SystemUpdatePlacement(t *testing.T) {
	user, assistant, system := provider.UserMessage, provider.AssistantMessage, provider.SystemMessage
	effort := func(texts ...string) provider.Message {
		content := []provider.Content{provider.ConfigurationUpdateContent(provider.ConfigurationUpdate{ReasoningEffort: provider.EffortLow})}
		for _, text := range texts {
			content = append(content, provider.TextContent(text))
		}
		return provider.Message{Role: provider.MessageRoleSystem, Content: content}
	}
	scoped := provider.Message{Role: provider.MessageRoleSystem, Content: []provider.Content{
		provider.InstructionsContent(provider.Instructions{Text: "S", Scope: provider.InstructionScopeTurn}),
	}}
	call := provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "run", Arguments: "{}"}),
	}}
	result := provider.Message{Role: provider.MessageRoleUser, Content: []provider.Content{
		provider.ToolResultContent(provider.ToolResult{ID: "call_1", Parts: []provider.Part{{Text: "ok"}}}),
	}}

	tests := []struct {
		name  string
		input []provider.Message
		want  []string
	}{
		{"before user messages", []provider.Message{user("A"), assistant("B"), system("S"), user("C"), user("D")},
			[]string{"user:A", "assistant:B", "user:C", "user:D", "system:S"}},
		{"before user messages in history", []provider.Message{user("A"), assistant("B"), system("S"), user("C"), assistant("D"), user("E")},
			[]string{"user:A", "assistant:B", "user:C", "system:S", "assistant:D", "user:E"}},
		{"between user messages of the first turn", []provider.Message{system("Base"), user("A"), system("S"), user("B")},
			[]string{"user:A", "user:B", "system:S"}},
		{"several updates keep their order", []provider.Message{user("A"), assistant("B"), system("S1"), user("C"), system("S2"), user("D")},
			[]string{"user:A", "assistant:B", "user:C", "user:D", "system:S1", "system:S2"}},
		{"between tool call and result", []provider.Message{user("A"), call, system("S"), result},
			[]string{"user:A", "assistant:tool_use", "user:tool_result", "system:S"}},
		{"skipped assistant turn", []provider.Message{user("A"), system("S"), assistant(""), user("B")},
			[]string{"user:A", "user:B", "system:S"}},
		{"valid position", []provider.Message{user("A"), system("S1"), system("S2"), assistant("B"), user("C")},
			[]string{"user:A", "system:S1", "system:S2", "assistant:B", "user:C"}},

		{"effort alone stays", []provider.Message{user("A"), assistant("B"), effort(), user("C")},
			[]string{"user:A", "assistant:B", "system[low]", "user:C"}},
		{"effort after text", []provider.Message{user("A"), assistant("B"), system("S"), effort(), user("C")},
			[]string{"user:A", "assistant:B", "user:C", "system:S", "system[low]"}},
		{"effort before text", []provider.Message{user("A"), assistant("B"), effort(), system("S"), user("C")},
			[]string{"user:A", "assistant:B", "system[low]", "user:C", "system:S"}},
		{"effort between user messages after text", []provider.Message{user("A"), assistant("B"), system("S"), user("C"), effort(), user("D")},
			[]string{"user:A", "assistant:B", "user:C", "user:D", "system:S", "system[low]"}},
		{"effort with text", []provider.Message{user("A"), assistant("B"), effort("S"), user("C")},
			[]string{"user:A", "assistant:B", "user:C", "system[low]:S"}},
		{"effort in valid position", []provider.Message{user("A"), system("S"), effort(), assistant("B"), user("C")},
			[]string{"user:A", "system:S", "system[low]", "assistant:B", "user:C"}},

		{"turn-scoped stays", []provider.Message{user("A"), system("S1"), scoped, assistant("B"), user("C")},
			[]string{"user:A", "system:S1", "system~:S", "assistant:B", "user:C"}},
	}

	completer, err := NewCompleter("http://localhost", "claude-sonnet-5-6")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := messageLayout(t, requestBody(t, completer, test.input, nil)); !slices.Equal(got, test.want) {
				t.Errorf("messages = %q, want %q", got, test.want)
			}
		})
	}
}

// Thinking signatures and the prompt cache bind to the messages already sent,
// so a later request must repeat them unchanged.
func TestConvertRequest_SystemUpdateKeepsHistory(t *testing.T) {
	completer, err := NewCompleter("http://localhost", "claude-sonnet-5-6")
	if err != nil {
		t.Fatal(err)
	}

	effort := provider.Message{Content: []provider.Content{provider.ConfigurationUpdateContent(provider.ConfigurationUpdate{ReasoningEffort: provider.EffortLow})}}
	turns := [][]provider.Message{
		{provider.SystemMessage("Base"), provider.UserMessage("env"), provider.SystemMessage("S1"), provider.UserMessage("one")},
		{provider.SystemMessage("S2"), effort, provider.UserMessage("env"), provider.UserMessage("two")},
		{effort, provider.UserMessage("three"), provider.SystemMessage("S3")},
		{provider.UserMessage("four")},
	}

	var input []provider.Message
	var sent []string
	for i, turn := range turns {
		input = append(input, turn...)
		body := requestBody(t, completer, input, nil)
		if system := body["system"].([]any); len(system) != 1 {
			t.Fatalf("turn %d changed the system prompt: %v", i, system)
		}
		layout := messageLayout(t, body)
		if len(layout) < len(sent) || !slices.Equal(layout[:len(sent)], sent) {
			t.Fatalf("turn %d rewrote history: %q, sent %q", i, layout, sent)
		}
		sent = layout
		input = append(input, provider.AssistantMessage(fmt.Sprint("answer ", i)))
	}
}
