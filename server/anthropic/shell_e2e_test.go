package anthropic

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func shellRequest(name string, stream bool) (string, map[string]any) {
	body := map[string]any{"model": "target", "stream": stream}
	user := []any{map[string]any{"role": "user", "content": "Propose an action."}}
	if name == "bash" {
		body["tools"] = []any{map[string]any{"type": "bash_20250124", "name": "bash"}}
		body["messages"], body["max_tokens"] = user, 1024
		return "messages", body
	}
	// Both declarations must work in either order, even alongside an ordinary bash function.
	body["tools"] = []any{
		map[string]any{"type": "local_shell"},
		map[string]any{"type": "shell", "environment": map[string]any{"type": "local"}},
		map[string]any{"type": "function", "name": "bash", "parameters": map[string]any{"type": "object"}},
	}
	body["input"] = user
	return "responses", body
}

func TestShellCallsAcrossProviders(t *testing.T) {
	for _, backend := range []string{"openai", "claude", "gemini"} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct{ name, args string }{
				{"shell", `{"commands":["first","second"],"timeout_ms":1000,"max_output_length":42}`},
				{"local_shell", `{"command":["printf","","$HOME","a b"],"env":{"A":"B"},"user":"guest","working_directory":"/tmp"}`},
				{"bash", `{"restart":true}`},
				{"bash", `{"command":"printf '$HOME'"}`},
			} {
				t.Run(fmt.Sprintf("%s/%s/stream=%v", backend, tc.name, stream), func(t *testing.T) {
					api, body := shellRequest(tc.name, stream)
					if api == "responses" && backend != "claude" {
						body["tool_choice"] = map[string]any{"type": tc.name}
					}
					client := featureClient(t, functionStream(backend, tc.name, "c1", tc.args), func(_ *http.Request, up map[string]any) {
						data, _ := json.Marshal(up["tools"])
						wire := string(data)
						require.Contains(t, wire, `"name":"`+tc.name+`"`)
						require.Contains(t, wire, `"properties"`)
						require.NotContains(t, wire, "bash_20250124")
						require.NotContains(t, wire, `"type":"shell"`)
						require.NotContains(t, wire, `"type":"local_shell"`)
						if backend == "openai" {
							require.Contains(t, wire, `"strict":false`)
						}
					})
					rec := featurePost(t, featureRouter(clientFunctionBackend(t, backend, client)), "/"+api, body)
					items := progressOutput(t, rec, api, stream)
					require.NotEmpty(t, items)
					call := items[len(items)-1].(map[string]any)
					var want map[string]any
					require.NoError(t, json.Unmarshal([]byte(tc.args), &want))
					if tc.name == "bash" {
						require.Equal(t, "tool_use", call["type"])
						require.Equal(t, "bash", call["name"])
						require.Equal(t, want, call["input"])
						require.Equal(t, "c1", call["id"])
					} else {
						if tc.name == "local_shell" {
							want["type"] = "exec"
						} else {
							require.Equal(t, map[string]any{"type": "local"}, call["environment"])
						}
						require.Equal(t, tc.name+"_call", call["type"])
						require.Equal(t, "c1", call["call_id"])
						require.Equal(t, want, call["action"])
					}
				})
			}
		}
	}
}

func TestShellReplayAcrossProviders(t *testing.T) {
	for _, backend := range []string{"openai", "responses", "chat", "claude", "gemini", "bedrock", "xai"} {
		for _, name := range []string{"bash", "shell", "local_shell"} {
			t.Run(backend+"/"+name, func(t *testing.T) {
				api, body := shellRequest(name, false)
				var sent map[string]any
				p := featureBackend(t, backend, func(_ *http.Request, up map[string]any) { sent = up })
				if name == "bash" {
					call := map[string]any{"type": "tool_use", "id": "c1", "name": "bash", "input": map[string]any{"command": "example"}}
					result := map[string]any{"type": "tool_result", "tool_use_id": "c1", "is_error": true, "content": "DECLINED"}
					body["messages"] = append(body["messages"].([]any), map[string]any{"role": "assistant", "content": []any{call}}, map[string]any{"role": "user", "content": []any{result}})
				} else {
					call := map[string]any{"type": name + "_call", "id": "sh_item", "call_id": "c1", "status": "completed"}
					result := map[string]any{"type": name + "_call_output"}
					if name == "local_shell" {
						call["action"] = map[string]any{"type": "exec", "command": []string{"example", "$HOME"}}
						result["id"], result["output"], result["status"] = "sh_item", "[]", "failed"
					} else {
						call["action"] = map[string]any{"commands": []string{"example", "second"}, "max_output_length": 42}
						result["call_id"], result["max_output_length"] = "c1", 42
						result["output"] = []any{
							map[string]any{"stdout": "ONE", "stderr": "ERR", "outcome": map[string]any{"type": "exit", "exit_code": 7}},
							map[string]any{"stdout": "TWO", "stderr": "", "outcome": map[string]any{"type": "timeout"}},
						}
					}
					body["input"] = append(body["input"].([]any), call, result)
				}
				rec := featurePost(t, featureRouter(p), "/"+api, body)
				require.Equal(t, 200, rec.Code, rec.Body.String())
				data, _ := json.Marshal(sent)
				wire := strings.ReplaceAll(string(data), `\"`, `"`)
				require.NotContains(t, wire, "shell_call")
				require.NotContains(t, wire, "bash_20250124")
				require.Contains(t, wire, "example")
				require.GreaterOrEqual(t, strings.Count(wire, "c1"), 2)
				switch name {
				case "shell":
					for _, part := range []string{`"exit_code":7`, `"type":"timeout"`, `"stdout":"ONE"`, `"stdout":"TWO"`, `"stderr":"ERR"`, `"max_output_length":42`} {
						require.Contains(t, wire, part)
					}
				case "local_shell":
					require.Contains(t, wire, "$HOME")
					require.Contains(t, wire, "[]")
				case "bash":
					require.Contains(t, wire, "DECLINED")
				}
				switch backend {
				case "claude", "gemini":
					require.Contains(t, wire, `"is_error":true`)
				case "bedrock":
					require.Contains(t, wire, `"status":"error"`)
				default:
					require.Contains(t, wire, "Tool execution failed.")
				}
			})
		}
	}
}

func TestShellRejectsInvalidRequestsAndActions(t *testing.T) {
	// The target model disallows forced tools. Preserve that restriction
	// rather than silently letting the model select a different command.
	api, forced := shellRequest("shell", false)
	forced["tool_choice"] = map[string]any{"type": "shell"}
	client := featureClient(t, "", func(_ *http.Request, _ map[string]any) { t.Fatal("sent unsupported forced choice") })
	rejected := featurePost(t, featureRouter(clientFunctionBackend(t, "claude", client)), "/"+api, forced)
	require.Equal(t, 400, rejected.Code)
	require.Contains(t, rejected.Body.String(), "does not support forced tool_choice")

	router := featureRouter(featureBackend(t, "openai", func(_ *http.Request, _ map[string]any) { t.Fatal("sent hosted request") }))
	for _, typ := range []string{"container_auto", "container_reference"} {
		rec := featurePost(t, router, "/responses", map[string]any{"model": "target", "input": "test", "tools": []any{map[string]any{"type": "shell", "environment": map[string]any{"type": typ}}}})
		require.Equal(t, 400, rec.Code)
		require.Contains(t, rec.Body.String(), "local environment")
	}
	for name, args := range map[string]string{"shell": `{"commands":["one",1]}`, "local_shell": `{"command":"string"}`, "bash": `{"commands":["first","second"]}`} {
		for _, stream := range []bool{false, true} {
			api, body := shellRequest(name, stream)
			client := featureClient(t, functionStream("openai", name, "c1", args), func(_ *http.Request, _ map[string]any) {})
			rec := featurePost(t, featureRouter(clientFunctionBackend(t, "openai", client)), "/"+api, body)
			wire := rec.Body.String()
			if !stream {
				require.Equal(t, 502, rec.Code, wire)
			}
			require.Contains(t, wire, "error")
			require.NotContains(t, wire, "response.output_item.done")
			require.NotContains(t, wire, "content_block_stop")
		}
	}
}
