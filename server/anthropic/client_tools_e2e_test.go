package anthropic

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
	"github.com/stretchr/testify/require"
)

const fixturePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
const literalInput = `{"input":"literal\\path\nα"}`

func clientToolRequest(scenario string) (api, name string, body map[string]any) {
	body = map[string]any{"model": "target"}
	prompt := []any{map[string]any{"role": "user", "content": "Use the tool once."}}
	switch scenario {
	case "messages":
		body["messages"], body["max_tokens"] = prompt, 1024
		body["tools"] = []any{map[string]any{"type": "computer_20251124", "name": "computer", "display_width_px": 1280, "display_height_px": 800}}
		return "messages", "computer", body
	case "responses":
		body["input"] = prompt
		body["tools"] = []any{map[string]any{"type": "computer", "display_width": 1280, "display_height": 800, "environment": "browser"}}
		return "responses", "computer", body
	default:
		tool := map[string]any{"type": "custom", "name": "code", "format": map[string]any{"type": "grammar", "syntax": "lark", "definition": "start: SOURCE"}}
		if scenario == "namespace" {
			tool["async"] = true
			tool = map[string]any{"type": "namespace", "name": "scripts", "tools": []any{tool}}
		}
		body["input"], body["tools"] = prompt, []any{tool}
		return "responses", "code", body
	}
}

func TestComputerAndCustomCallsAcrossProviders(t *testing.T) {
	for _, backend := range []string{"openai", "claude", "gemini"} {
		for _, stream := range []bool{true, false} {
			for scenario, args := range map[string]string{
				"messages":  `{"action":"left_click_drag","start_coordinate":[0,3],"coordinate":[7,8]}`,
				"responses": `{"actions":[{"type":"move","x":0,"y":1},{"type":"click","button":"left","x":5,"y":6},{"type":"screenshot"}]}`,
				"custom":    custom.Wrap(literalInput),
				"namespace": custom.Wrap(literalInput),
			} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", backend, scenario, stream), func(t *testing.T) {
					api, name, body := clientToolRequest(scenario)
					body["stream"] = stream
					if backend != "claude" && scenario == "responses" {
						body["tool_choice"] = map[string]any{"type": "computer"}
					}
					if backend != "claude" && scenario == "custom" {
						body["tool_choice"] = map[string]any{"type": "custom", "name": name}
					}
					if scenario == "namespace" && backend != "openai" {
						name = "scripts_code"
					}
					wire := functionStream(backend, name, "tool_1", args)
					if scenario == "namespace" && backend == "openai" {
						wire = strings.Replace(wire, `"name":"code"`, `"name":"code","namespace":"scripts","async":true`, 1)
					}
					client := featureClient(t, wire, func(_ *http.Request, request map[string]any) {
						data, _ := json.Marshal(request["tools"])
						require.Contains(t, string(data), `"name":"`+name+`"`)
						for _, v := range []string{`"type":"computer"`, `"type":"custom"`, "computer_20251124"} {
							require.NotContains(t, string(data), v)
						}
						if scenario == "custom" || scenario == "namespace" {
							require.Contains(t, string(data), "start: SOURCE")
							require.Contains(t, string(data), `"required":["input"]`)
						} else {
							require.Contains(t, string(data), "1280x800")
						}
					})
					rec := featurePost(t, featureRouter(clientFunctionBackend(t, backend, client)), "/"+api, body)
					items := progressOutput(t, rec, api, stream)
					require.NotEmpty(t, items)
					item := items[len(items)-1].(map[string]any)
					var expected map[string]any
					require.NoError(t, json.Unmarshal([]byte(args), &expected))
					switch scenario {
					case "messages":
						require.Equal(t, "tool_use", item["type"])
						require.Equal(t, "tool_1", item["id"])
						require.Equal(t, expected, item["input"])
					case "responses":
						require.Equal(t, "computer_call", item["type"])
						require.Equal(t, expected["actions"], item["actions"])
						require.Equal(t, []any{}, item["pending_safety_checks"])
					default:
						require.Equal(t, "custom_tool_call", item["type"])
						require.Equal(t, literalInput, item["input"])
						require.Equal(t, "code", item["name"])
						if scenario == "namespace" {
							require.Equal(t, "scripts", item["namespace"])
							require.Equal(t, true, item["async"])
						}
					}
					if api == "responses" {
						require.Equal(t, "tool_1", item["call_id"])
					}
				})
			}
		}
	}
}

func TestComputerAndCustomReplayAcrossProviders(t *testing.T) {
	for _, backend := range []string{"openai", "responses", "claude", "gemini", "chat", "bedrock", "xai"} {
		for _, scenario := range []string{"messages", "responses", "custom", "namespace"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				api, name, body := clientToolRequest(scenario)
				switch scenario {
				case "messages":
					call := map[string]any{"type": "tool_use", "id": "tool_1", "name": name, "input": map[string]any{"action": "zoom", "region": []int{1, 2, 30, 40}}}
					img := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": fixturePNG}}
					result := map[string]any{"type": "tool_result", "tool_use_id": "tool_1", "content": []any{img}}
					body["messages"] = append(body["messages"].([]any), map[string]any{"role": "assistant", "content": []any{call}}, map[string]any{"role": "user", "content": []any{result}})
				case "responses":
					checks := []any{map[string]any{"id": "check_7", "code": "verify", "message": "review"}}
					call := map[string]any{"type": "computer_call", "call_id": "tool_1", "actions": []any{map[string]any{"type": "move", "x": 9, "y": 7}, map[string]any{"type": "screenshot"}}, "pending_safety_checks": checks}
					result := map[string]any{"type": "computer_call_output", "status": "incomplete", "call_id": "tool_1", "acknowledged_safety_checks": checks, "output": map[string]any{"type": "computer_screenshot", "image_url": "data:image/png;base64," + fixturePNG}}
					body["input"] = append(body["input"].([]any), call, result)
				default:
					call := map[string]any{"type": "custom_tool_call", "call_id": "tool_1", "name": name, "input": literalInput}
					if scenario == "namespace" {
						call["namespace"], call["async"] = "scripts", true
					}
					result := map[string]any{"type": "custom_tool_call_output", "call_id": "tool_1", "output": "DECLINED", "status": "incomplete"}
					body["input"] = append(body["input"].([]any), call, result)
				}
				var wire string
				p := featureBackend(t, backend, func(_ *http.Request, request map[string]any) { data, _ := json.Marshal(request); wire = string(data) })
				rec := featurePost(t, featureRouter(p), "/"+api, body)
				require.Equal(t, 200, rec.Code, rec.Body.String())
				require.NotContains(t, wire, "custom_tool_call")
				require.NotContains(t, wire, "computer_call")
				require.Equal(t, 2, strings.Count(wire, "tool_1"), "expected one call and one result")
				switch scenario {
				case "responses":
					require.Contains(t, wire, "pending_safety_checks")
					require.Contains(t, wire, "acknowledged_safety_checks")
					require.Equal(t, 2, strings.Count(wire, "check_7"))
					require.Contains(t, wire, fixturePNG)
					require.Contains(t, strings.ReplaceAll(wire, `\"`, `"`), `"x":9`)
				case "messages":
					require.Contains(t, wire, fixturePNG)
					require.Contains(t, strings.ReplaceAll(wire, `\"`, `"`), `"region":[1,2,30,40]`)
				default:
					want := literalInput
					if backend == "openai" || backend == "responses" || backend == "chat" || backend == "xai" {
						want = custom.Wrap(want)
					}
					data, _ := json.Marshal(want)
					require.Contains(t, wire, string(data))
					require.Contains(t, wire, "DECLINED")
					if scenario == "namespace" {
						require.Contains(t, wire, "scripts")
					}
				}
				if scenario != "messages" {
					switch backend {
					case "claude", "gemini":
						if backend == "claude" && scenario == "responses" {
							require.NotContains(t, wire, `"is_error":true`)
							require.Contains(t, wire, "Tool execution failed.")
						} else {
							require.Contains(t, wire, `"is_error":true`)
						}
					case "bedrock":
						if scenario == "responses" {
							// Claude on Bedrock accepts screenshots with the failure in text.
							require.Contains(t, wire, `"status":"success"`)
							require.NotContains(t, wire, `"status":"error"`)
							require.Contains(t, wire, "Tool execution failed.")
						} else {
							require.Contains(t, wire, `"status":"error"`)
						}
					default:
						require.Contains(t, wire, "Tool execution failed.")
					}
				}
			})
		}
	}
}

func TestMalformedClientActions(t *testing.T) {
	for scenario, args := range map[string]string{
		"messages":  `{"action":"mouse_move","coordinate":[10]}`,
		"responses": `{"actions":[{"type":"screenshot"},{"type":"click","button":"left"}]}`,
		"custom":    `{"input":null}`,
	} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stream=%v", scenario, stream), func(t *testing.T) {
				api, name, body := clientToolRequest(scenario)
				body["stream"] = stream
				client := featureClient(t, functionStream("openai", name, "c1", args), func(_ *http.Request, _ map[string]any) {})
				rec := featurePost(t, featureRouter(clientFunctionBackend(t, "openai", client)), "/"+api, body)
				wire := rec.Body.String()
				if !stream {
					require.Equal(t, 502, rec.Code, wire)
				}
				require.Contains(t, wire, "error")
				require.NotContains(t, wire, "response.output_item.done")
				require.NotContains(t, wire, "content_block_stop")
			})
		}
	}
}

func TestComputerErrorRequiresTextInMessages(t *testing.T) {
	_, name, body := clientToolRequest("messages")
	call := map[string]any{"type": "tool_use", "id": "bad", "name": name, "input": map[string]any{"action": "screenshot"}}
	image := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": fixturePNG}}
	result := map[string]any{"type": "tool_result", "is_error": true, "tool_use_id": "bad", "content": []any{image}}
	body["messages"] = append(body["messages"].([]any),
		map[string]any{"role": "assistant", "content": []any{call}},
		map[string]any{"role": "user", "content": []any{result}})
	router := featureRouter(featureBackend(t, "openai", func(_ *http.Request, _ map[string]any) {
		t.Error("invalid image-only error reached upstream")
	}))
	for _, stream := range []bool{true, false} {
		body["stream"] = stream
		rec := featurePost(t, router, "/messages", body)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "requires error text")
	}
}

func TestComputerReplayRejectsNonObjectAction(t *testing.T) {
	_, _, body := clientToolRequest("responses")
	body["input"] = append(body["input"].([]any), map[string]any{
		"type": "computer_call", "call_id": "call_bad",
		"actions": []any{map[string]any{"type": "screenshot"}, "click"},
	})
	router := featureRouter(featureBackend(t, "claude", func(_ *http.Request, _ map[string]any) {
		t.Error("partial action batch reached upstream")
	}))
	for _, stream := range []bool{true, false} {
		body["stream"] = stream
		rec := featurePost(t, router, "/responses", body)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "input[1].actions[1]")
	}
}
