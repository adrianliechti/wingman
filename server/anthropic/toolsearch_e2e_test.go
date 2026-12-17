package anthropic

import (
	"encoding/json/v2"
	"fmt"
	"io"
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

// Every backend receives ordinary functions on both sides of a discovery.
func functionStream(backend, name, id, args string) string {
	switch backend {
	case "claude":
		return strings.ReplaceAll(strings.Replace(claudeFunctionStream(name), `"{\"goal\":\"lookup\"}"`, fmt.Sprintf("%q", args), 1), "toolu_1", id)
	case "gemini":
		return strings.ReplaceAll(strings.Replace(geminiFunctionStream(name), `{"goal":"lookup"}`, args, 1), "toolu_1", id)
	default:
		return fmt.Sprintf("data: "+`{"type":"response.completed","response":{"id":"resp_%s","model":"gpt-6-astra","status":"completed","output":[{"type":"function_call","id":"fc_%s","call_id":%q,"name":%q,"arguments":%q,"status":"completed"}],"usage":{"input_tokens":20,"output_tokens":30}}}`+"\n\n", id, id, id, name, args)
	}
}

func searchStream(backend, api string) string {
	args := `{"query":"lookup"}`
	if api == "messages" {
		args = `{"pattern":"lookup"}`
	}
	return functionStream(backend, "search_tools", "search_1", args)
}

func searchClient(t *testing.T, capture func(map[string]any), wires ...string) *http.Client {
	t.Helper()
	return &http.Client{Transport: featureTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			return nil, err
		}
		capture(body)
		if len(wires) == 0 {
			t.Fatal("unexpected extra inference round")
		}
		wire := wires[0]
		wires = wires[1:]
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire)), Request: r}, nil
	})}
}

func checkLocalReplay(t *testing.T, backend string, sent map[string]any) {
	t.Helper()
	data, _ := json.Marshal(sent)
	wire := string(data)
	if strings.Contains(wire, "tool_search") || strings.Contains(wire, "defer_loading") || strings.Contains(wire, "wmts_") || !strings.Contains(wire, "search_tools") || !strings.Contains(wire, "Loaded functions: lookup") || !strings.Contains(wire, "Done") || !strings.Contains(wire, "call_1") {
		t.Fatalf("unexpected replay: %s", wire)
	}
	tools := sent["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "lookup" {
		t.Fatalf("wrong loaded tools: %v", tools)
	}
	if backend == "gemini" {
		input := sent["input"].([]any)
		if sent["store"] != false || len(input) != 7 {
			t.Fatalf("unexpected Gemini history: %v", input)
		}
		for i, name := range []string{"search_tools", "lookup"} {
			thought := input[1+3*i].(map[string]any)
			call := input[2+3*i].(map[string]any)
			result := input[3+3*i].(map[string]any)
			if thought["type"] != "thought" || thought["signature"] != "skip_thought_signature_validator" || call["type"] != "function_call" || call["name"] != name || result["type"] != "function_result" || call["id"] != result["call_id"] {
				t.Fatalf("missing thought or broken pair: %v", input)
			}
		}
	}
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
							wires := []string{}
							if backend == source {
								wires = append(wires, searchStream(backend, api), functionStream(backend, "lookup", "call_1", "{}"))
							}
							if backend == target {
								wires = append(wires, map[string]string{"claude": claudeFeatureStream, "openai": responsesFeatureStream, "gemini": geminiFeatureStream}[backend])
							}
							client := searchClient(t, func(body map[string]any) { requests[backend] = append(requests[backend], body) }, wires...)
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
						want := []string{"server_tool_use", "tool_search_tool_result", "tool_use"}
						if api == "responses" {
							want = []string{"tool_search_call", "tool_search_output", "function_call"}
						}
						if !reflect.DeepEqual(types, want) || !strings.Contains(string(data), "search_1") || !strings.Contains(string(data), "lookup") {
							t.Fatalf("wrong client discovery: %s", data)
						}
						if len(requests[source]) != 2 {
							t.Fatalf("got %d rounds", len(requests[source]))
						}
						first, _ := json.Marshal(requests[source][0]["tools"])
						second, _ := json.Marshal(requests[source][1])
						if strings.Contains(string(first), "lookup") || !strings.Contains(string(first), "search_tools") || strings.Contains(string(second), "defer_loading") || !strings.Contains(string(second), "Loaded functions: lookup") {
							t.Fatalf("wrong discovery requests: %s then %s", first, second)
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
						checkLocalReplay(t, target, sent)
					})
				}
			}
		}
	}
}

// Routing may change the signature realm on replay.
func TestRoutedGeminiToolSearchReplay(t *testing.T) {
	for _, member := range []string{"gemini", "other"} {
		t.Run(member, func(t *testing.T) {
			var sent map[string]any
			client := searchClient(t, func(body map[string]any) { sent = body }, searchStream("gemini", "responses"), functionStream("gemini", "lookup", "call_1", "{}"), geminiFeatureStream)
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
			checkLocalReplay(t, "gemini", sent)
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
				if len(sent["tools"].([]any)) != 1 {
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
				if len(tools) != 2 || tools[0].(map[string]any)["name"] != "tool_search" || tools[1].(map[string]any)["name"] != "crm_lookup" {
					t.Fatalf("wrong client search tools: %v", tools)
				}
				wire, _ := json.Marshal(sent)
				if strings.Contains(string(wire), "defer_loading") || strings.Contains(string(wire), "tool_reference") || !strings.Contains(string(wire), "Loaded functions: crm_lookup") {
					t.Fatalf("wrong client result: %s", wire)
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
				if strings.Contains(wire, "defer_loading") || strings.Contains(wire, "tool_reference") || strings.Contains(wire, `"other"`) || strings.Contains(wire, `"lookup"`) != (i == 1) {
					t.Fatalf("wrong visible functions: %s", wire)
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
			client := searchClient(t, func(map[string]any) {}, searchStream("openai", "responses"), functionStream("openai", "lookup", "call_1", "{}"))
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
			if caller, _ := blocks[0].(map[string]any)["caller"].(map[string]any); caller["type"] != "direct" {
				t.Fatalf("server_tool_use requires a caller: %v", blocks[0])
			}

			client = searchClient(t, func(map[string]any) {}, searchStream("claude", "responses"), functionStream("claude", "crm_lookup", "call_1", "{}"))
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
			loaded := items[1].(map[string]any)["tools"].([]any)[0].(map[string]any)
			fn := items[2].(map[string]any)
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
		{"regex", `{"pattern":"absent","limit":10}`, `{"type":"tool_search_tool_search_result","tool_references":[]}`},
		{"bm25", `{"query":"find weather"}`, `{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"weather"}]}`},
		{"regex", `{"pattern":"("}`, `{"type":"tool_search_tool_result_error","error_code":"invalid_tool_input"}`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.variant, tc.input, stream), func(t *testing.T) {
				name := "tool_search_tool_" + tc.variant
				var sent map[string]any
				client := searchClient(t, func(body map[string]any) { sent = body }, functionStream("claude", "search_tools", "srvtoolu_a", tc.input), claudeFeatureStream, claudeFeatureStream)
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
				want := []any{map[string]any{"type": "server_tool_use", "id": "srvtoolu_a", "name": name, "input": input, "caller": map[string]any{"type": "direct"}},
					map[string]any{"type": "tool_search_tool_result", "tool_use_id": "srvtoolu_a", "content": result}}
				if len(out) != 4 || out[3].(map[string]any)["text"] != "done" {
					t.Fatalf("wrong result: %v", out)
				}
				if tc.input == `{"pattern":"("}` {
					errMsg := out[1].(map[string]any)["content"].(map[string]any)["error_message"]
					if !strings.Contains(fmt.Sprint(errMsg), "invalid pattern") {
						t.Fatalf("missing pattern error: %v", out)
					}
					result.(map[string]any)["error_message"] = errMsg
				}
				if !reflect.DeepEqual(out[:2], want) {
					t.Fatalf("wrong hosted search: %v, want %v", out, want)
				}
				body["messages"] = []any{user, map[string]any{"role": "assistant", "content": out}, user}
				rec = featurePost(t, router, "/messages", body)
				if rec.Code != 200 {
					t.Fatalf("replay: %s", rec.Body)
				}
				data, _ := json.Marshal(sent)
				if strings.Contains(string(data), "server_tool_use") || !strings.Contains(string(data), "search_tools") || strings.Contains(string(data), "defer_loading") {
					t.Fatalf("wrong search replay: %s", data)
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
