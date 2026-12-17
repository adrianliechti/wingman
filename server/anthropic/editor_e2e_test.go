package anthropic

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/anthropic"
	"github.com/adrianliechti/wingman/pkg/provider/google"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
	"github.com/adrianliechti/wingman/test/harness"
	"github.com/stretchr/testify/require"
)

const editorPatch = "*** Begin Patch\n*** Add File: alpha.txt\n+FIRST\n*** Update File: beta.txt\n*** Move to: renamed.txt\n@@\n-before\n+SECOND\n*** End Patch\n"

// Inspect the outgoing request. A plausible final answer alone cannot prove
// that the provider received the whole patch or the failure status.
func TestEditorReplayAcrossProviders(t *testing.T) {
	for _, backend := range []string{"openai", "responses", "claude", "gemini", "chat", "bedrock"} {
		for _, scenario := range []string{"multiple", "move", "failed", "insert", "insert_failed"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				var sent map[string]any
				capture := func(_ *http.Request, request map[string]any) { sent = request }
				p := featureBackend(t, backend, capture)
				path := "/responses"
				user := map[string]any{"role": "user", "content": "Inspect the result."}
				body := map[string]any{"model": "target"}
				var patch string
				switch scenario {
				case "multiple", "move":
					patch = editorPatch
					if scenario == "move" {
						patch = "*** Begin Patch\n*** Update File: alpha.txt\n*** Move to: renamed.txt\n*** End Patch"
					}
					body["tools"] = []any{map[string]any{"type": "custom", "name": "apply_patch"}}
					body["input"] = []any{user,
						map[string]any{"type": "custom_tool_call", "name": "apply_patch", "call_id": "c1", "input": patch},
						map[string]any{"type": "custom_tool_call_output", "call_id": "c1", "output": "ACK"},
					}
				case "failed":
					body["tools"] = []any{map[string]any{"type": "apply_patch"}}
					body["input"] = []any{user,
						map[string]any{"type": "apply_patch_call", "call_id": "c1", "status": "completed", "operation": map[string]any{"type": "delete_file", "path": "alpha.txt"}},
						map[string]any{"type": "apply_patch_call_output", "call_id": "c1", "status": "failed", "output": "LOCKED"},
					}
				case "insert", "insert_failed":
					path = "/messages"
					body["max_tokens"] = 1024
					body["tools"] = []any{map[string]any{"type": "text_editor_20250728", "name": "str_replace_based_edit_tool"}}
					args := map[string]any{"command": "insert", "insert_line": 7, "insert_text": "SENTINEL", "path": "alpha.txt"}
					body["messages"] = []any{user,
						map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "name": "str_replace_based_edit_tool", "id": "c1", "input": args}}},
						map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": "ACK", "is_error": scenario == "insert_failed"}}},
					}
				}
				rec := featurePost(t, featureRouter(p), path, body)
				require.Equal(t, 200, rec.Code, rec.Body.String())
				data, err := json.Marshal(sent)
				require.NoError(t, err)
				wire := string(data)
				require.Contains(t, wire, "c1")
				require.NotContains(t, wire, "text_editor_20250728")
				require.NotContains(t, wire, `"type":"apply_patch"`)
				require.NotContains(t, wire, `"type":"custom_tool_call"`)
				switch scenario {
				case "multiple", "move":
					want := patch
					if backend == "responses" || backend == "openai" || backend == "chat" {
						want = custom.Wrap(patch)
					}
					encoded, _ := json.Marshal(want)
					require.Contains(t, wire, string(encoded))
					require.Contains(t, wire, "ACK")
				case "failed":
					require.Contains(t, wire, "LOCKED")
					require.Contains(t, wire, "delete_file")
					require.NotContains(t, wire, "apply_patch_call_output")
				case "insert", "insert_failed":
					require.Contains(t, wire, "SENTINEL")
					require.Contains(t, strings.ReplaceAll(wire, `\"`, `"`), `"insert_line":7`)
				}
				if scenario == "failed" || scenario == "insert_failed" {
					switch backend {
					case "gemini", "claude":
						require.Contains(t, wire, `"is_error":true`)
					case "bedrock":
						require.Contains(t, wire, `"status":"error"`)
					default:
						require.Contains(t, wire, "Tool execution failed.")
					}
				}
			})
		}
	}
}

func TestFreeformPatchAcrossProviders(t *testing.T) {
	for _, backend := range []string{"openai", "claude", "gemini"} {
		for _, stream := range []bool{false, true} {
			format := "json"
			if stream {
				format = "sse"
			}
			t.Run(backend+"/"+format, func(t *testing.T) {
				wire := functionStream(backend, "apply_patch", "c1", custom.Wrap(editorPatch))
				client := featureClient(t, wire, func(_ *http.Request, sent map[string]any) {
					data, _ := json.Marshal(sent["tools"])
					require.Contains(t, string(data), `"required":["input"]`)
					require.Contains(t, string(data), "start: patch")
					require.NotContains(t, string(data), `"type":"apply_patch"`)
				})
				p := clientFunctionBackend(t, backend, client)
				rec := featurePost(t, featureRouter(p), "/responses", map[string]any{
					"model": "target", "input": "Edit both files", "stream": stream,
					"tools": []any{map[string]any{"type": "custom", "name": "apply_patch", "format": map[string]any{"type": "grammar", "syntax": "lark", "definition": "start: patch"}}},
				})
				require.Equal(t, 200, rec.Code, rec.Body.String())
				var reply map[string]any
				if stream {
					events, err := harness.ParseSSE(rec.Body)
					require.NoError(t, err)
					var done bool
					for _, event := range events {
						switch event.Event {
						case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
							t.Fatal("leaked argument wrapper")
						case "response.custom_tool_call_input.done":
							require.Equal(t, editorPatch, event.Data["input"])
							done = true
						case "response.completed":
							reply = event.Data["response"].(map[string]any)
						}
					}
					require.True(t, done)
				} else {
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
				}
				require.Len(t, reply["output"], 1)
				item := reply["output"].([]any)[0].(map[string]any)
				require.Equal(t, "custom_tool_call", item["type"])
				require.Equal(t, "c1", item["call_id"])
				require.Equal(t, editorPatch, item["input"])
			})
		}
	}
}

func clientFunctionBackend(t *testing.T, backend string, client *http.Client) provider.Completer {
	t.Helper()
	var p provider.Completer
	var err error
	switch backend {
	case "openai":
		p, err = openai.NewResponder("https://api.openai.com/v1", "gpt-6.3-astra", openai.WithClient(client))
	case "claude":
		p, err = anthropic.NewCompleter("https://upstream.invalid", "claude-sonnet-5-5", anthropic.WithClient(client))
	case "gemini":
		p, err = google.NewCompleter("gemini-4-carbon", google.WithToken("test"), google.WithClient(client))
	}
	require.NoError(t, err)
	return p
}
