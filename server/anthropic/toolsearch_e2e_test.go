package anthropic

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/adapter/signatures"
	"github.com/adrianliechti/wingman/pkg/provider/anthropic"
	"github.com/adrianliechti/wingman/pkg/provider/google"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/pkg/router"
	"github.com/adrianliechti/wingman/server/openai/responses"
	"github.com/adrianliechti/wingman/test/harness"

	"github.com/go-chi/chi/v5"
)

func searchStream(backend string) string {
	if backend == "gemini" {
		return `data: {"event_type":"interaction.created","interaction":{"id":"int_search","model":"gemini-4-hydrogen","status":"in_progress"}}

data: {"event_type":"step.start","index":0,"step":{"type":"tool_search_call","id":"tsc_g","signature":""}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"tool_search_call","arguments":{"function_names":["lookup"]},"signature":"call-signature"}}

data: {"event_type":"step.stop","index":0}

data: {"event_type":"step.start","index":1,"step":{"type":"tool_search_result","call_id":"tsc_g","signature":""}}

data: {"event_type":"step.delta","index":1,"delta":{"type":"tool_search_result","result":[{"type":"function","name":"default_api:lookup","parameters":{"type":"object","properties":{}}}],"signature":"result-signature"}}

data: {"event_type":"step.stop","index":1}

data: {"event_type":"step.start","index":2,"step":{"type":"function_call","id":"call_1","name":"lookup","arguments":{}}}

data: {"event_type":"step.stop","index":2}

data: {"event_type":"interaction.completed","interaction":{"id":"int_search","status":"requires_action"}}

`
	}
	var wire strings.Builder
	emit := func(kind, data string) { fmt.Fprintf(&wire, "event: %s\ndata: %s\n\n", kind, data) }
	if backend == "claude" {
		emit("message_start", `{"type":"message_start","message":{"id":"msg_search","role":"assistant","model":"claude-fable-5-1","content":[],"usage":{"input_tokens":20,"output_tokens":0}}}`)
		for i, block := range []string{
			`{"type":"text","text":"Searching."}`,
			`{"type":"server_tool_use","id":"srv_1","name":"tool_search_tool_regex","input":{}}`,
			`{"type":"tool_search_tool_result","tool_use_id":"srv_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"lookup"}]}}`,
			`{"type":"text","text":"Found it."}`,
			`{"type":"tool_use","id":"call_1","name":"lookup","input":{}}`,
		} {
			emit("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, block))
			if i == 1 {
				emit("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"pattern\":\"lookup\"}"}}`)
			}
			emit("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
		}
		emit("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":30}}`)
		emit("message_stop", `{"type":"message_stop"}`)
	} else {
		emit("response.created", `{"type":"response.created","response":{"id":"resp_search","model":"gpt-6-astra","status":"in_progress","output":[]}}`)
		items := []string{
			`{"type":"tool_search_call","id":"tsc_1","call_id":null,"execution":"server","status":"completed","arguments":{"paths":["lookup"]}}`,
			`{"type":"tool_search_output","id":"tso_1","call_id":null,"execution":"server","status":"completed","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}},"defer_loading":true}]}`,
			`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","namespace":"lookup","arguments":"{}","status":"completed"}`,
		}
		for i, item := range items {
			if i == 2 {
				emit("response.output_item.added", fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":%s}`, i, item))
				emit("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":2,"delta":"{}"}`)
			}
			emit("response.output_item.done", fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item))
		}
		emit("response.completed", fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_search","model":"gpt-6-astra","status":"completed","output":[%s],"usage":{"input_tokens":20,"output_tokens":30}}}`, strings.Join(items, ",")))
	}
	return wire.String()
}

func TestToolSearchAcrossAPIsAndProvidersE2E(t *testing.T) {
	backends := []string{"claude", "openai", "gemini"}
	for _, source := range backends {
		for _, target := range backends {
			for _, api := range []string{"messages", "responses"} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s-to-%s/%s/stream=%t", source, target, api, stream), func(t *testing.T) {
						requests := map[string][]map[string]any{}
						cfg := &config.Config{Policy: noop.New()}
						for _, backend := range backends {
							client := featureClient(t, searchStream(backend), func(_ *http.Request, body map[string]any) { requests[backend] = append(requests[backend], body) })
							switch backend {
							case "gemini":
								p, _ := google.NewCompleter("gemini-4-hydrogen", google.WithToken("test"), google.WithClient(client))
								cfg.RegisterCompleter(backend, signatures.ScopedTo(backend, p))
							case "claude":
								p, _ := anthropic.NewCompleter("https://upstream.invalid", "claude-fable-5-1", anthropic.WithClient(client))
								cfg.RegisterCompleter(backend, signatures.ScopedTo(backend, p))
							case "openai":
								p, _ := openai.NewResponder("https://upstream.invalid", "gpt-6-astra", openai.WithClient(client))
								cfg.RegisterCompleter(backend, signatures.ScopedTo(backend, p))
							}
						}
						router := chi.NewRouter()
						New(cfg).Attach(router)
						responses.New(cfg).Attach(router)
						body := map[string]any{"model": source, "stream": stream}
						history := []any{map[string]any{"role": "user", "content": "Use lookup."}}
						schema := map[string]any{"type": "object", "properties": map[string]any{}}
						if api == "messages" {
							body["max_tokens"], body["messages"] = 1024, history
							body["tools"] = []any{map[string]any{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"}, map[string]any{"name": "lookup", "input_schema": schema, "defer_loading": true}}
						} else {
							body["input"] = history
							body["tools"] = []any{map[string]any{"type": "tool_search"}, map[string]any{"type": "function", "name": "lookup", "parameters": schema, "defer_loading": true}}
						}
						rec := featurePost(t, router, "/"+api, body)
						if rec.Code != 200 {
							t.Fatalf("initial request: %d %s", rec.Code, rec.Body)
						}
						var output []any
						if stream {
							events, _ := harness.ParseSSE(rec.Body)
							for _, event := range events {
								switch event.Event {
								case "content_block_start":
									output = append(output, event.Data["content_block"])
								case "content_block_delta":
									block := output[int(event.Data["index"].(float64))].(map[string]any)
									delta := event.Data["delta"].(map[string]any)
									if delta["type"] == "input_json_delta" {
										var input any
										if err := json.Unmarshal([]byte(delta["partial_json"].(string)), &input); err != nil {
											t.Fatal(err)
										}
										block["input"] = input
									} else if delta["type"] == "text_delta" {
										previous, _ := block["text"].(string)
										block["text"] = previous + delta["text"].(string)
									}
								case "response.completed":
									output = event.Data["response"].(map[string]any)["output"].([]any)
								case "error":
									t.Fatalf("stream error: %v", event.Data)
								}
							}
						} else {
							var result map[string]any
							json.Unmarshal(rec.Body.Bytes(), &result)
							field := "content"
							if api == "responses" {
								field = "output"
							}
							output, _ = result[field].([]any)
						}
						var types []string
						for _, raw := range output {
							types = append(types, raw.(map[string]any)["type"].(string))
						}
						data, _ := json.Marshal(output)
						searchID := "srv_1"
						if source == "openai" {
							searchID = "tsc_1"
						} else if source == "gemini" {
							searchID = "wmts_"
						}
						if !strings.Contains(string(data), "tool_search") || !strings.Contains(string(data), searchID) || !strings.Contains(string(data), "lookup") {
							t.Fatalf("missing search state: %s", data)
						}
						if source == "claude" && !strings.Contains(string(data), `"pattern":"lookup"`) {
							t.Fatalf("lost streamed server_tool_use input arguments: %s", data)
						}
						if source == "claude" && api == "messages" && !reflect.DeepEqual(types, []string{"text", "server_tool_use", "tool_search_tool_result", "text", "tool_use"}) {
							t.Fatalf("changed signed block order: %v", types)
						}
						body["model"], body["stream"] = target, false
						if api == "messages" {
							body["messages"] = append(history, map[string]any{"role": "assistant", "content": output}, map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "Done"}}})
						} else {
							body["input"] = append(append(history, output...), map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "Done"})
						}
						rec = featurePost(t, router, "/"+api, body)
						if rec.Code != 200 {
							t.Fatalf("replay: %d %s", rec.Code, rec.Body)
						}
						sent := requests[target][len(requests[target])-1]
						data, _ = json.Marshal(sent)
						if strings.Contains(string(data), "wmts_") {
							t.Fatalf("leaked encoded search ID upstream: %s", data)
						}
						if target == "gemini" {
							if source != "gemini" {
								if strings.Contains(string(data), "tool_search") || strings.Contains(string(data), "defer_loading") || !strings.Contains(string(data), "lookup") || !strings.Contains(string(data), "Done") {
									t.Fatalf("expected inline fallback on unsigned history: %s", data)
								}
								return
							}
							input := sent["input"].([]any)
							if sent["store"] != false || len(input) != 6 {
								t.Fatalf("wrong stateless history: %s", data)
							}
							// Gemini wants a thought signature on the function call
							// even after signed search steps.
							want := []any{
								map[string]any{"type": "tool_search_call", "id": "tsc_g", "arguments": map[string]any{"function_names": []any{"lookup"}}, "signature": "call-signature"},
								map[string]any{"type": "tool_search_result", "call_id": "tsc_g", "result": []any{map[string]any{"type": "function", "name": "lookup", "parameters": schema}}, "signature": "result-signature"},
								map[string]any{"type": "thought", "signature": "skip_thought_signature_validator"},
								map[string]any{"type": "function_call", "id": "call_1", "name": "lookup", "arguments": map[string]any{}},
							}
							if !reflect.DeepEqual(input[1:5], want) || input[5].(map[string]any)["call_id"] != "call_1" {
								t.Fatalf("changed Gemini search steps: %v", input)
							}
						} else if target == "claude" {
							tool := sent["tools"].([]any)[1].(map[string]any)
							if tool["defer_loading"] != true || !strings.Contains(string(data), "tool_search_tool_result") || strings.Contains(string(data), "lookup_lookup") {
								t.Fatalf("lost deferred replay: %s", data)
							}
						} else {
							var sawResult, sawCall bool
							for _, raw := range sent["input"].([]any) {
								item := raw.(map[string]any)
								if item["type"] == "tool_search_output" {
									tool := item["tools"].([]any)[0].(map[string]any)
									if tool["parameters"] == nil || tool["defer_loading"] != true || item["call_id"] != nil {
										t.Fatalf("invalid loaded definition: %v", item)
									}
									sawResult = true
								}
								if item["type"] == "function_call" {
									if item["namespace"] != "lookup" {
										t.Fatalf("lost loaded-tool namespace: %v", item)
									}
									sawCall = true
								}
							}
							if !sawResult || !sawCall {
								t.Fatalf("lost search replay: %s", data)
							}
						}
					})
				}
			}
		}
	}
}

// A router leaves realm-scoped search signatures to its members, so the one
// that ran a hosted search replays its signed steps. Another member gets the
// plain ID and falls back to the inline catalog.
func TestRoutedGeminiToolSearchReplay(t *testing.T) {
	for _, member := range []string{"gemini", "other"} {
		t.Run(member, func(t *testing.T) {
			var sent map[string]any
			client := featureClient(t, searchStream("gemini"), func(_ *http.Request, body map[string]any) { sent = body })
			gemini, _ := google.NewCompleter("gemini-4-hydrogen", google.WithToken("test"), google.WithClient(client))
			cfg := &config.Config{Policy: noop.New()}
			cfg.RegisterCompleter("first", signatures.ScopedTo("gemini", gemini))
			routed, err := router.NewCompleter([]provider.Completer{signatures.ScopedTo(member, gemini)}, func(candidates []int, _ []*router.ProviderStats) int { return candidates[0] })
			if err != nil {
				t.Fatal(err)
			}
			cfg.RegisterCompleter("routed", routed)
			mux := chi.NewRouter()
			responses.New(cfg).Attach(mux)

			history := []any{map[string]any{"role": "user", "content": "Use lookup."}}
			body := map[string]any{"model": "first", "input": history, "tools": []any{
				map[string]any{"type": "tool_search"},
				map[string]any{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}, "defer_loading": true},
			}}
			output := progressOutput(t, featurePost(t, mux, "/responses", body), "responses", false)
			body["model"] = "routed"
			body["input"] = append(append(history, output...), map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "Done"})
			if rec := featurePost(t, mux, "/responses", body); rec.Code != 200 {
				t.Fatalf("replay: %d %s", rec.Code, rec.Body)
			}
			data, _ := json.Marshal(sent)
			native := strings.Contains(string(data), `"signature":"call-signature"`) && strings.Contains(string(data), `"signature":"result-signature"`) && strings.Contains(string(data), "defer_loading")
			if native != (member == "gemini") || strings.Contains(string(data), "wmts_") {
				t.Fatalf("native replay = %t: %s", native, data)
			}
		})
	}
}

func TestToolSearchFallbackAcrossProvidersE2E(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_REGION", "us-east-1")
	for _, backend := range []string{"chat", "gemini", "xai", "bedrock"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", backend, stream), func(t *testing.T) {
				var sent map[string]any
				p := featureBackend(t, backend, func(_ *http.Request, body map[string]any) { sent = body })
				body := map[string]any{"model": "target", "stream": stream, "max_tokens": 1024,
					"tools": []any{
						map[string]any{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"},
						map[string]any{"name": "lookup", "input_schema": map[string]any{"type": "object", "properties": map[string]any{}}, "defer_loading": true},
					},
					"messages": []any{
						map[string]any{"role": "user", "content": "Use lookup."},
						map[string]any{"role": "assistant", "content": []any{
							map[string]any{"type": "server_tool_use", "id": "srvtoolu_1", "name": "tool_search_tool_regex", "input": map[string]any{"pattern": "lookup"}},
							map[string]any{"type": "tool_search_tool_result", "tool_use_id": "srvtoolu_1", "content": map[string]any{"type": "tool_search_tool_search_result", "tool_references": []any{map[string]any{"type": "tool_reference", "tool_name": "lookup"}}}},
							map[string]any{"type": "tool_use", "id": "call_1", "name": "lookup", "input": map[string]any{}},
						}},
						map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "READY-7"}}},
					},
				}
				rec := featurePost(t, featureRouter(p), "/messages", body)
				if rec.Code != 200 || !strings.Contains(rec.Body.String(), "done") {
					t.Fatalf("fallback failed: %d %s", rec.Code, rec.Body)
				}
				data, _ := json.Marshal(sent)
				wire := string(data)
				if strings.Contains(wire, "tool_search") || !strings.Contains(wire, "lookup") || !strings.Contains(wire, "READY-7") || !strings.Contains(wire, "call_1") {
					t.Fatalf("fallback lost tool state: %s", wire)
				}
			})
		}
	}
}

func claudeFunctionStream(name string) string {
	return fmt.Sprintf(`event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"claude-opus-5","content":[],"usage":{"input_tokens":20,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":%q,"input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"goal\":\"lookup\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":12}}

event: message_stop
data: {"type":"message_stop"}

`, name)
}

func geminiFunctionStream(name string) string {
	return fmt.Sprintf(`data: {"event_type":"interaction.created","interaction":{"id":"int_call","model":"gemini-4-hydrogen","status":"in_progress"}}

data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"toolu_1","name":%q,"arguments":{"goal":"lookup"}}}

data: {"event_type":"step.stop","index":0}

data: {"event_type":"interaction.completed","interaction":{"id":"int_call","status":"requires_action"}}

`, name)
}

func TestClientToolSearchAcrossProviders(t *testing.T) {
	for _, backend := range []string{"claude", "gemini"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", backend, stream), func(t *testing.T) {
				var sent map[string]any
				post := func(name string, body map[string]any) map[string]any {
					t.Helper()
					capture := func(_ *http.Request, b map[string]any) { sent = b }
					var p provider.Completer
					var err error
					if backend == "gemini" {
						client := featureClient(t, geminiFunctionStream(name), capture)
						p, err = google.NewCompleter("gemini-4-hydrogen", google.WithToken("test"), google.WithClient(client))
					} else {
						client := featureClient(t, claudeFunctionStream(name), capture)
						p, err = anthropic.NewCompleter("https://upstream.invalid", "claude-opus-5", anthropic.WithClient(client))
					}
					if err != nil {
						t.Fatal(err)
					}
					rec := featurePost(t, featureRouter(p), "/responses", body)
					out := progressOutput(t, rec, "responses", stream)
					if len(out) != 1 {
						t.Fatalf("expected one caller-owned item, got %v", out)
					}
					return out[0].(map[string]any)
				}
				schema := map[string]any{"type": "object", "properties": map[string]any{"goal": map[string]any{"type": "string"}}}
				user := map[string]any{"role": "user", "content": "Find lookup."}
				body := map[string]any{"model": "target", "stream": stream, "input": []any{user},
					"tools": []any{
						map[string]any{"type": "tool_search", "execution": "client", "parameters": schema},
						map[string]any{"type": "function", "name": "other", "parameters": schema, "defer_loading": true},
					}}
				call := post("tool_search", body)
				if backend == "gemini" && len(sent["tools"].([]any)) != 1 {
					t.Fatalf("client search exposed a deferred definition: %v", sent["tools"])
				}
				if call["type"] != "tool_search_call" || call["execution"] != "client" || call["call_id"] != "toolu_1" || call["arguments"].(map[string]any)["goal"] != "lookup" {
					t.Fatalf("client cannot answer the search: %v", call)
				}

				loaded := map[string]any{"type": "namespace", "name": "crm", "description": "Customers", "tools": []any{
					map[string]any{"type": "function", "name": "lookup", "parameters": schema, "defer_loading": true},
				}}
				body["input"] = []any{user, call, map[string]any{"type": "tool_search_output", "call_id": call["call_id"], "execution": "client", "tools": []any{loaded}}}
				fn := post("crm_lookup", body)
				if fn["type"] != "function_call" || fn["name"] != "lookup" || fn["namespace"] != "crm" {
					t.Fatalf("lost the namespace of a dynamically registered tool: %v", fn)
				}
				tools := sent["tools"].([]any)
				if backend == "gemini" {
					// Client retrieval returns a function definition inside the
					// function_result and never uses defer_loading on the wire.
					search := tools[0].(map[string]any)
					if len(tools) != 1 || search["type"] != "tool_search" || search["execution"] != "client" || search["name"] != "tool_search" || !reflect.DeepEqual(search["parameters"], schema) {
						t.Fatalf("unexpected client search declaration: %v", tools)
					}
					input := sent["input"].([]any)
					prev, result := input[len(input)-2].(map[string]any), input[len(input)-1].(map[string]any)
					want := []any{map[string]any{"type": "function", "name": "crm_lookup", "parameters": schema}}
					if prev["type"] != "function_call" || prev["id"] != call["call_id"] || result["type"] != "function_result" || result["call_id"] != call["call_id"] || result["name"] != "tool_search" || !reflect.DeepEqual(result["result"], want) {
						t.Fatalf("client retrieval history: %v", input)
					}
					return
				}
				if len(tools) != 3 || tools[2].(map[string]any)["name"] != "crm_lookup" || tools[2].(map[string]any)["defer_loading"] != true {
					t.Fatalf("invalid catalog: %v", tools)
				}
				msgs := sent["messages"].([]any)
				result := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
				ref := result["content"].([]any)[0].(map[string]any)
				if result["type"] != "tool_result" || result["tool_use_id"] != call["call_id"] || ref["type"] != "tool_reference" || ref["tool_name"] != "crm_lookup" {
					t.Fatalf("invalid client search replay: %v", result)
				}
			})
		}
	}
}

func TestMessagesCustomToolSearchAcrossProviders(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
	user := map[string]any{"role": "user", "content": "Look up a customer."}
	ref := map[string]any{"type": "tool_reference", "tool_name": "lookup"}
	result := map[string]any{"type": "tool_result", "tool_use_id": "call_find", "content": []any{ref}}
	before := []any{user}
	after := []any{user,
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "call_find", "name": "find", "input": map[string]any{}}}},
		map[string]any{"role": "user", "content": []any{result}},
	}
	body := map[string]any{"model": "target", "max_tokens": 1024, "tools": []any{
		map[string]any{"name": "find", "input_schema": schema},
		map[string]any{"name": "lookup", "input_schema": schema, "defer_loading": true},
		map[string]any{"name": "other", "input_schema": schema, "defer_loading": true},
	}}
	for _, backend := range []string{"claude", "responses", "claude-legacy", "chat", "gemini", "xai"} {
		t.Run(backend, func(t *testing.T) {
			var sent map[string]any
			p := featureBackend(t, backend, func(_ *http.Request, b map[string]any) { sent = b })
			router := featureRouter(p)
			for i, history := range [][]any{before, after} {
				body["messages"] = history
				rec := featurePost(t, router, "/messages", body)
				if rec.Code != 200 {
					t.Fatalf("status %d: %s", rec.Code, rec.Body)
				}
				data, _ := json.Marshal(sent)
				wire := string(data)
				if i == 1 && (!strings.Contains(wire, "call_find") || !strings.Contains(wire, "lookup")) {
					t.Fatalf("lost a custom search result: %s", wire)
				}
				switch backend {
				case "claude":
					if strings.Count(wire, `"defer_loading":true`) != 2 || strings.Count(wire, `"type":"tool_reference"`) != i {
						t.Fatalf("expected a stable deferred catalog and native references: %s", wire)
					}
				case "responses", "gemini":
					tools := sent["tools"].([]any)
					callType := "function_call_output"
					if backend == "gemini" {
						callType = "function_result"
					}
					if len(tools) != 1+i || strings.Contains(wire, "defer_loading") || strings.Contains(wire, `"name":"other"`) ||
						i == 1 && (tools[1].(map[string]any)["name"] != "lookup" || !strings.Contains(wire, callType)) {
						t.Fatalf("only referenced tools should become callable: %s", wire)
					}
				default:
					if strings.Contains(wire, "defer_loading") || strings.Contains(wire, "tool_reference") || !strings.Contains(wire, "other") {
						t.Fatalf("invalid inline catalog: %s", wire)
					}
				}
			}
		})
	}
	// Claude answers both with a 400.
	for want, content := range map[string][]any{
		"missing": {map[string]any{"type": "tool_reference", "tool_name": "missing"}},
		"mixed":   {map[string]any{"type": "text", "text": "Best match"}, ref},
	} {
		result["content"] = content
		for _, path := range []string{"/messages", "/messages/count_tokens"} {
			router := featureRouter(featureBackend(t, "claude", func(_ *http.Request, _ map[string]any) { t.Fatal("sent an invalid reference upstream") }))
			rec := featurePost(t, router, path, body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
			}
		}
	}
}

// A forced tool_choice narrows the declared tools. Claude rejects a reference
// to a tool the request no longer declares.
func TestMessagesToolReferenceWithForcedChoice(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
	body := map[string]any{"model": "target", "max_tokens": 1024,
		"tool_choice": map[string]any{"type": "tool", "name": "lookup"},
		"tools": []any{
			map[string]any{"name": "find", "input_schema": schema},
			map[string]any{"name": "lookup", "input_schema": schema, "defer_loading": true},
			map[string]any{"name": "other", "input_schema": schema, "defer_loading": true},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "Look up a customer."},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "call_find", "name": "find", "input": map[string]any{}}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call_find", "content": []any{
				map[string]any{"type": "tool_reference", "tool_name": "lookup"},
				map[string]any{"type": "tool_reference", "tool_name": "other"},
			}}}},
		}}
	for _, backend := range []string{"claude", "chat", "gemini"} {
		t.Run(backend, func(t *testing.T) {
			var sent map[string]any
			router := featureRouter(featureBackend(t, backend, func(_ *http.Request, b map[string]any) { sent = b }))
			if rec := featurePost(t, router, "/messages", body); rec.Code != 200 {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			data, _ := json.Marshal(sent)
			wire := string(data)
			if len(sent["tools"].([]any)) != 1 || strings.Contains(wire, "tool_reference") || !strings.Contains(wire, `lookup`) || !strings.Contains(wire, `\nother"`) {
				t.Fatalf("expected the reference names as separate text: %s", wire)
			}
		})
	}
}

func TestHostedToolSearchNamesAcrossProviders(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			schema := map[string]any{"type": "object", "properties": map[string]any{}}
			client := featureClient(t, searchStream("openai"), func(_ *http.Request, b map[string]any) {
				if b["tools"].([]any)[0].(map[string]any)["type"] != "tool_search" {
					t.Fatalf("missing hosted search: %v", b)
				}
			})
			gpt, err := openai.NewResponder("https://upstream.invalid", "gpt-5.4", openai.WithClient(client))
			if err != nil {
				t.Fatal(err)
			}
			rec := featurePost(t, featureRouter(gpt), "/messages", map[string]any{
				"model": "target", "stream": stream, "max_tokens": 512, "messages": []any{map[string]any{"role": "user", "content": "Search."}},
				"tools": []any{map[string]any{"type": "tool_search_tool_bm25_20251119", "name": "tool_search_tool_bm25"},
					map[string]any{"name": "lookup", "input_schema": schema, "defer_loading": true}},
			})
			blocks := progressOutput(t, rec, "messages", stream)
			if blocks[0].(map[string]any)["name"] != "tool_search_tool_bm25" {
				t.Fatalf("changed BM25 into a different search tool: %v", blocks)
			}

			wire := strings.ReplaceAll(searchStream("claude"), "lookup", "crm_lookup")
			client = featureClient(t, wire, func(_ *http.Request, b map[string]any) {})
			claude, err := anthropic.NewCompleter("https://upstream.invalid", "claude-sonnet-4-6", anthropic.WithClient(client))
			if err != nil {
				t.Fatal(err)
			}
			rec = featurePost(t, featureRouter(claude), "/responses", map[string]any{
				"model": "target", "stream": stream, "input": "Search.",
				"tools": []any{map[string]any{"type": "tool_search"},
					map[string]any{"type": "namespace", "name": "crm", "description": "Customers", "tools": []any{
						map[string]any{"type": "function", "name": "lookup", "parameters": schema, "defer_loading": true},
					}}},
			})
			items := progressOutput(t, rec, "responses", stream)
			loaded := items[2].(map[string]any)["tools"].([]any)[0].(map[string]any)
			fn := items[4].(map[string]any)
			if loaded["type"] != "namespace" || loaded["name"] != "crm" || loaded["description"] != "Customers" || fn["namespace"] != "crm" || fn["name"] != "lookup" {
				t.Fatalf("inconsistent search result and call: %v", items)
			}
			child := loaded["tools"].([]any)[0].(map[string]any)
			if child["name"] != "lookup" || child["parameters"] == nil || child["defer_loading"] != true {
				t.Fatalf("lost loaded definition: %v", child)
			}
		})
	}
}

// https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool
// An empty result and an execution error are both successful Messages
// responses. Neither should ask the application to answer the server call.
func TestMessagesToolSearchSpec(t *testing.T) {
	for _, tc := range []struct{ variant, input, result string }{
		{"regex", `{"pattern":"weather","limit":10}`, `{"type":"tool_search_tool_search_result","tool_references":[]}`},
		{"bm25", `{"query":"find weather"}`, `{"type":"tool_search_tool_result_error","error_code":"unavailable","error_message":"Search timed out"}`},
		{"regex", `{"pattern":"("}`, `{"type":"tool_search_tool_result_error","error_code":"invalid_tool_input","error_message":"Invalid pattern"}`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.variant, tc.input, stream), func(t *testing.T) {
				name := "tool_search_tool_" + tc.variant
				var wire strings.Builder
				emit := func(kind, payload string) { fmt.Fprintf(&wire, "event: %s\ndata: %s\n\n", kind, payload) }
				emit("message_start", `{"type":"message_start","message":{"id":"msg_test","role":"assistant","content":[],"usage":{"input_tokens":10}}}`)
				emit("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_a","name":%q,"input":{}}}`, name))
				emit("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, tc.input))
				emit("content_block_stop", `{"type":"content_block_stop","index":0}`)
				emit("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_a","content":%s}}`, tc.result))
				emit("content_block_stop", `{"type":"content_block_stop","index":1}`)
				emit("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}`)
				emit("message_stop", `{"type":"message_stop"}`)
				var sent map[string]any
				client := featureClient(t, wire.String(), func(_ *http.Request, b map[string]any) { sent = b })
				c, err := anthropic.NewCompleter("https://upstream.invalid", "claude-sonnet-4-6", anthropic.WithClient(client))
				if err != nil {
					t.Fatal(err)
				}
				router := featureRouter(c)
				user := map[string]any{"role": "user", "content": "Find the weather tool."}
				body := map[string]any{"model": "target", "max_tokens": 512, "stream": stream, "messages": []any{user},
					"tools": []any{map[string]any{"type": name + "_20251119", "name": name}, map[string]any{"name": "weather", "defer_loading": true, "input_schema": map[string]any{"type": "object"}}}}
				rec := featurePost(t, router, "/messages", body)
				if !strings.Contains(rec.Body.String(), `"stop_reason":"end_turn"`) {
					t.Fatalf("unexpected stop reason: %s", rec.Body)
				}
				out := progressOutput(t, rec, "messages", stream)
				var input, result any
				if err := json.Unmarshal([]byte(tc.input), &input); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(tc.result), &result); err != nil {
					t.Fatal(err)
				}
				want := []any{map[string]any{"type": "server_tool_use", "id": "srvtoolu_a", "name": name, "input": input},
					map[string]any{"type": "tool_search_tool_result", "tool_use_id": "srvtoolu_a", "content": result}}
				if !reflect.DeepEqual(out, want) {
					t.Fatalf("wrong hosted search: %v, want %v", out, want)
				}
				body["messages"] = []any{user, map[string]any{"role": "assistant", "content": out}, user}
				rec = featurePost(t, router, "/messages", body)
				if rec.Code != 200 {
					t.Fatalf("replay: %s", rec.Body)
				}
				if got := sent["messages"].([]any)[1].(map[string]any)["content"]; !reflect.DeepEqual(got, want) {
					t.Fatalf("changed server history: %v", got)
				}
				if decl := sent["tools"].([]any)[0].(map[string]any); decl["name"] != name || decl["type"] != name+"_20251119" {
					t.Fatalf("wrong declaration: %v", decl)
				}
			})
		}
	}
}

func TestMessagesToolSearchInvalidDeclarations(t *testing.T) {
	search := map[string]any{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"}
	for _, tc := range []struct {
		name  string
		tools []any
	}{
		{"all deferred", []any{map[string]any{"name": "lookup", "defer_loading": true, "input_schema": map[string]any{"type": "object"}}}},
		{"deferred search counts", []any{map[string]any{"type": "tool_search_tool_bm25_20251119", "name": "tool_search_tool_bm25", "defer_loading": true}, map[string]any{"name": "lookup", "defer_loading": true, "input_schema": map[string]any{"type": "object"}}}},
		{"cache breakpoint on deferred tool", []any{search, map[string]any{"name": "lookup", "defer_loading": true, "input_schema": map[string]any{"type": "object"}, "cache_control": map[string]any{"type": "ephemeral"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := featureRouter(messagesContractCompleter{})
			body := map[string]any{"model": "target", "max_tokens": 512, "messages": []any{map[string]any{"role": "user", "content": "Find lookup"}}, "tools": tc.tools}
			rec := featurePost(t, router, "/messages", body)
			if rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_request_error") {
				t.Fatalf("expected a request error, got %d %s", rec.Code, rec.Body)
			}
		})
	}
	// Claude accepts a deferred search tool next to a loaded tool.
	rec := featurePost(t, featureRouter(messagesContractCompleter{}), "/messages", map[string]any{
		"model": "target", "max_tokens": 512, "messages": []any{map[string]any{"role": "user", "content": "Find lookup"}},
		"tools": []any{map[string]any{"type": "tool_search_tool_bm25_20251119", "name": "tool_search_tool_bm25", "defer_loading": true}, map[string]any{"name": "ping", "input_schema": map[string]any{"type": "object"}}},
	})
	if rec.Code != 200 {
		t.Fatalf("rejected a deferred search tool: %d %s", rec.Code, rec.Body)
	}
}

func TestMessagesToolSearchInvalidHistory(t *testing.T) {
	for _, tc := range []struct{ name, reference, reply, want string }{
		{"missing definition", "missing", "Continue", "missing"},
		{"answering server search", "lookup", "tool_result", "server_tool_use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "srvtoolu_abc"
			var reply any = tc.reply
			if tc.reply == "tool_result" {
				reply = []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "Done"}}
			}
			history := []any{
				map[string]any{"role": "user", "content": "Find lookup"},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "server_tool_use", "id": id, "name": "tool_search_tool_regex", "input": map[string]any{"pattern": "lookup"}},
					map[string]any{"type": "tool_search_tool_result", "tool_use_id": id, "content": map[string]any{
						"type": "tool_search_tool_search_result", "tool_references": []any{map[string]any{"type": "tool_reference", "tool_name": tc.reference}},
					}},
				}},
				map[string]any{"role": "user", "content": reply},
			}
			body := map[string]any{"model": "target", "max_tokens": 512, "messages": history, "tools": []any{
				map[string]any{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"},
				map[string]any{"name": "lookup", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
			}}
			rec := featurePost(t, featureRouter(messagesContractCompleter{}), "/messages", body)
			if rec.Code != 400 || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("unexpected history response: %d %s", rec.Code, rec.Body)
			}
		})
	}
}
