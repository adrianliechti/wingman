package openai

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/stretchr/testify/require"
)

func TestCompleterCustomToolSchema(t *testing.T) {
	for _, tc := range []struct {
		endpoint, model string
		strict          bool
	}{
		{"https://api.openai.com/v1", "gpt-4o", true},
		{"https://example.openai.azure.com/openai/v1", "deployment", true},
		{"https://proxy.test/v1", "gpt-5.6", true},
		{"https://proxy.test/v1", "gpt-6.3-astra", true},
		{"https://proxy.test/v1", "gpt-oss-20b", false},
		{"https://proxy.test/v1", "other", false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			client := &http.Client{Transport: responderLifecycleTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var body struct {
					Tools []struct {
						Type     string         `json:"type"`
						Function map[string]any `json:"function"`
					} `json:"tools"`
				}
				require.NoError(t, json.UnmarshalRead(r.Body, &body))
				require.Len(t, body.Tools, 2)
				require.Equal(t, "function", body.Tools[0].Type)
				fn := body.Tools[0].Function
				require.Equal(t, "functions_exec", fn["name"])
				require.Equal(t, tc.strict, fn["strict"])
				params := fn["parameters"].(map[string]any)
				require.Equal(t, []any{"input"}, params["required"])
				if tc.strict {
					require.Equal(t, false, params["additionalProperties"])
				}
				require.Equal(t, false, body.Tools[1].Function["strict"])
				const chunk = `{"id":"r","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"functions_exec","arguments":"{\"input\":\"\"}"}}]},"finish_reason":"tool_calls"}]}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(strings.NewReader("data: " + chunk + "\n\ndata: [DONE]\n\n")), Request: r}, nil
			})}
			c, err := NewCompleter(tc.endpoint, tc.model, WithToken("test"), WithClient(client))
			require.NoError(t, err)
			opts := &provider.CompleteOptions{Tools: []provider.Tool{
				{Name: "functions", Tools: []provider.Tool{{Name: "exec", Kind: provider.ToolKindCustom}}},
				{Name: "apply_patch", Kind: provider.ToolKindTextEditor},
			}}
			var acc provider.CompletionAccumulator
			for chunk, err := range c.Complete(t.Context(), []provider.Message{provider.UserMessage("test")}, opts) {
				require.NoError(t, err)
				acc.Add(*chunk)
			}
			calls := acc.Result().Message.ToolCalls()
			require.Len(t, calls, 1)
			require.Equal(t, provider.ToolKindCustom, calls[0].Kind)
			require.Equal(t, "functions", calls[0].Namespace)
			require.Empty(t, calls[0].Arguments)
		})
	}
}

// An upstream that repeats the function name on later fragments must not reset
// the freeform buffer: re-creating it mid-stream would silently discard every
// fragment accumulated so far, and the client would receive a custom tool call
// with a truncated (or empty) input.
func TestCompleterCustomToolBufferSurvivesRepeatedName(t *testing.T) {
	chunks := []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_x","function":{"name":"run_python","arguments":"{\"input\":\"print("}}]}}]}`,
		// same call, name repeated — the reset bug dropped everything above here
		`{"id":"c1","object":"chat.completion.chunk","model":"test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"run_python","arguments":"\\\"a — b\\\""}}]}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":")\"}"}}]}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")

		for _, chunk := range chunks {
			w.Write([]byte("data: " + chunk + "\n\n"))
		}

		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	completer, err := NewCompleter(server.URL, "test")

	if err != nil {
		t.Fatalf("new completer: %v", err)
	}

	options := &provider.CompleteOptions{
		Tools: []provider.Tool{{Kind: provider.ToolKindCustom, Name: "run_python"}},
	}

	acc := provider.CompletionAccumulator{}

	for completion, err := range completer.Complete(t.Context(), []provider.Message{provider.UserMessage("hi")}, options) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}

		acc.Add(*completion)
	}

	calls := acc.Result().Message.ToolCalls()

	if len(calls) != 1 {
		t.Fatalf("expected 1 tool call, got %d: %+v", len(calls), calls)
	}

	const want = `print("a — b")`

	if calls[0].Arguments != want {
		t.Fatalf("freeform input lost fragments:\n want %q\n got  %q", want, calls[0].Arguments)
	}
}

// A stream cut short by the token limit leaves the emulated wrapper unfinished.
// The flush must recover the freeform text that arrived — handing the raw
// `{"input":"...` prefix to a client that registered the tool as freeform would
// surface JSON where it expects source code.
func TestCompleterCustomToolFlushDoesNotLeakWrapperOnTruncation(t *testing.T) {
	chunks := []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_t","function":{"name":"run_python","arguments":"{\"input\":\"print("}}]}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"test","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")

		for _, chunk := range chunks {
			w.Write([]byte("data: " + chunk + "\n\n"))
		}

		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	completer, err := NewCompleter(server.URL, "test")

	if err != nil {
		t.Fatalf("new completer: %v", err)
	}

	options := &provider.CompleteOptions{
		Tools: []provider.Tool{{Kind: provider.ToolKindCustom, Name: "run_python"}},
	}

	acc := provider.CompletionAccumulator{}

	for completion, err := range completer.Complete(t.Context(), []provider.Message{provider.UserMessage("hi")}, options) {
		if err != nil {
			t.Fatalf("complete: %v", err)
		}

		acc.Add(*completion)
	}

	calls := acc.Result().Message.ToolCalls()

	if len(calls) != 1 {
		t.Fatalf("expected 1 tool call, got %d: %+v", len(calls), calls)
	}

	if strings.Contains(calls[0].Arguments, `"input"`) {
		t.Fatalf("the emulated wrapper leaked to the client: %q", calls[0].Arguments)
	}

	if calls[0].Arguments != "print(" {
		t.Fatalf("expected the partial freeform text:\n want %q\n got  %q", "print(", calls[0].Arguments)
	}
}

// finish_reason drives whether downstream marks the turn truncated, which is
// what makes a partial tool call distinguishable from a malformed one.
func TestToCompletionStatusMapsFinishReason(t *testing.T) {
	tests := []struct {
		reason string
		want   provider.CompletionStatus
	}{
		{"length", provider.CompletionStatusIncomplete},
		{"model_length", provider.CompletionStatusIncomplete},
		{"content_filter", provider.CompletionStatusRefused},
		{"stop", ""},
		{"tool_calls", ""},
		{"", ""},
	}

	for _, tt := range tests {
		if got := toCompletionStatus(tt.reason); got != tt.want {
			t.Errorf("toCompletionStatus(%q) = %q, want %q", tt.reason, got, tt.want)
		}
	}
}

// End-to-end over the stream: a turn cut short by the token limit must surface
// as an incomplete completion, not a normal one.
func TestCompleterReportsIncompleteOnLengthFinishReason(t *testing.T) {
	chunks := []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"test","choices":[{"index":0,"delta":{"content":"partial"}}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"test","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")

		for _, chunk := range chunks {
			w.Write([]byte("data: " + chunk + "\n\n"))
		}

		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	completer, err := NewCompleter(server.URL, "test")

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

	if status := acc.Result().Status; status != provider.CompletionStatusIncomplete {
		t.Fatalf("status = %q, want %q", status, provider.CompletionStatusIncomplete)
	}
}
