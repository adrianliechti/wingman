package responses

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/test/harness"
)

func TestDeclaredToolNamesDoNotBecomeHostedSearch(t *testing.T) {
	for _, toolType := range []ToolType{ToolTypeFunction, ToolTypeCustom} {
		for _, namespace := range []string{"", "helpers"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/namespace=%s/stream=%t", toolType, namespace, stream), func(t *testing.T) {
					name := "tool_search_tool_regex"
					tool := Tool{Type: toolType, Name: name, Parameters: map[string]any{"type": "object"}}
					if namespace != "" {
						tool = Tool{Type: ToolTypeNamespace, Name: namespace, Tools: []Tool{tool}}
					}
					completer := &toolSearchCompleter{reply: provider.ToolCall{ID: "call_mine", Name: name, Namespace: namespace, Arguments: `{"pattern":"weather"}`}}
					cfg := &config.Config{Policy: noop.New()}
					cfg.RegisterCompleter("test", completer)
					body, _ := json.Marshal(map[string]any{"model": "test", "input": "check", "stream": stream, "tools": []Tool{{Type: ToolTypeToolSearch, Execution: "server"}, tool}})
					rec := httptest.NewRecorder()
					New(cfg).handleResponses(rec, httptest.NewRequest(http.MethodPost, "/responses", bytes.NewReader(body)))
					if rec.Code != http.StatusOK {
						t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
					}
					var result map[string]any
					if stream {
						events, err := harness.ParseSSE(rec.Body)
						if err != nil {
							t.Fatal(err)
						}
						for _, event := range events {
							if event.Event == "response.completed" {
								result = event.Data["response"].(map[string]any)
							}
							if strings.Contains(event.Event, "tool_search") {
								t.Fatalf("caller tool emitted hosted search event: %s", event.Event)
							}
						}
					} else if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					output := result["output"].([]any)
					want := "function_call"
					if toolType == ToolTypeCustom {
						want = "custom_tool_call"
					}
					if len(output) != 1 {
						t.Fatalf("output=%v", output)
					}
					item := output[0].(map[string]any)
					if item["type"] != want || item["name"] != name || namespace != "" && item["namespace"] != namespace {
						t.Fatalf("caller tool was reclassified: %v", item)
					}
				})
			}
		}
	}
}

// toolSearchCompleter captures what the provider sees and replies with one
// tool_search_call so we can verify the output round-trip.
type toolSearchCompleter struct {
	t *testing.T

	gotTools     []provider.Tool
	gotMessages  []provider.Message
	gotReasoning *provider.ReasoningOptions

	reply provider.ToolCall
}

func (c *toolSearchCompleter) Complete(_ context.Context, messages []provider.Message, options *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		if options != nil {
			c.gotTools = options.Tools
			c.gotReasoning = options.ReasoningOptions
		}
		c.gotMessages = messages

		yield(&provider.Completion{
			ID:     "resp_ts",
			Model:  "tool-search-model",
			Status: provider.CompletionStatusCompleted,
			Message: &provider.Message{
				Role: provider.MessageRoleAssistant,
				Content: []provider.Content{
					provider.ToolCallContent(c.reply),
				},
			},
		}, nil)
	}
}

// TestToolSearchRequestAndResponse verifies:
//   - A `tool_search` tool definition reaches the provider as a Tool with
//     Kind=ToolSearch and the execution/parameters preserved.
//   - A function tool tagged `defer_loading: true` arrives with Deferred set.
//   - When the model emits a tool_search_call, wingman serializes it back to
//     codex as `{"type":"tool_search_call", ...}` with arguments+execution intact.
func TestToolSearchRequestAndResponse(t *testing.T) {
	const modelID = "tool-search-model"

	completer := &toolSearchCompleter{
		t: t,
		reply: provider.ToolCall{
			ID:        "call_ts_1",
			Name:      "tool_search",
			Kind:      provider.ToolKindToolSearch,
			Execution: "client",
			Arguments: `{"paths":["mcp__weather__"]}`,
		},
	}

	cfg := &config.Config{Policy: noop.New()}
	cfg.RegisterCompleter(modelID, completer)

	body := []byte(`{
		"model": "` + modelID + `",
		"stream": false,
		"tools": [
			{
				"type": "tool_search",
				"execution": "client",
				"description": "Find project-specific tools.",
				"parameters": {"type":"object","properties":{"goal":{"type":"string"}},"required":["goal"]}
			},
			{
				"type": "function",
				"name": "rare_helper",
				"description": "Rarely needed.",
				"parameters": {"type":"object"},
				"defer_loading": true
			}
		],
		"input": "find me a tool"
	}`)

	req := httptest.NewRequest(http.MethodPost, "/responses", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	New(cfg).handleResponses(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var sawToolSearch, sawDeferredFn bool
	for _, tool := range completer.gotTools {
		if tool.Kind == provider.ToolKindToolSearch {
			sawToolSearch = true
			if tool.Execution != "client" {
				t.Fatalf("tool_search execution lost: %q", tool.Execution)
			}
			if tool.Parameters == nil {
				t.Fatalf("tool_search parameters lost")
			}
		}
		if tool.Name == "rare_helper" {
			sawDeferredFn = true
			if tool.Deferred == nil || !*tool.Deferred {
				t.Fatalf("defer_loading not passed through on function tool: %+v", tool)
			}
		}
	}
	if !sawToolSearch {
		t.Fatalf("tool_search tool not forwarded to provider: %+v", completer.gotTools)
	}
	if !sawDeferredFn {
		t.Fatalf("deferred function tool not forwarded to provider: %+v", completer.gotTools)
	}

	var resp struct {
		Output []map[string]any `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v\n%s", err, rec.Body.String())
	}
	if len(resp.Output) != 1 {
		t.Fatalf("expected 1 output item, got %+v", resp.Output)
	}
	item := resp.Output[0]
	if item["type"] != "tool_search_call" {
		t.Fatalf("expected tool_search_call output, got %+v", item)
	}
	if item["call_id"] != "call_ts_1" {
		t.Fatalf("call_id mismatch: %+v", item)
	}
	if item["execution"] != "client" {
		t.Fatalf("execution mismatch: %+v", item)
	}
	if args, ok := item["arguments"].(map[string]any); !ok {
		t.Fatalf("arguments not a JSON object: %+v", item)
	} else if paths, ok := args["paths"].([]any); !ok || len(paths) != 1 || paths[0] != "mcp__weather__" {
		t.Fatalf("arguments.paths mismatch: %+v", args)
	}
}

// TestAdditionalToolsInputReachesProvider covers tools supplied through a
// leading additional_tools input item instead of the request-level tools field.
func TestAdditionalToolsInputReachesProvider(t *testing.T) {
	const modelID = "additional-tools-model"

	completer := &toolSearchCompleter{
		t:     t,
		reply: provider.ToolCall{ID: "call_customer", Name: "get_customer", Arguments: `{"customer_id":"cus_123"}`},
	}

	cfg := &config.Config{Policy: noop.New()}
	cfg.RegisterCompleter(modelID, completer)

	body := []byte(`{
		"model": "` + modelID + `",
		"stream": false,
		"reasoning": {"context": "all_turns"},
		"input": [
			{
				"type": "additional_tools",
				"role": "developer",
				"tools": [
					{
						"type": "function",
						"name": "get_customer",
						"description": "Look up a customer by ID.",
						"parameters": {
							"type": "object",
							"properties": {"customer_id": {"type": "string"}},
							"required": ["customer_id"],
							"additionalProperties": false
						}
					},
					{"type": "web_search"}
				]
			},
			{
				"type": "message",
				"role": "user",
				"content": [{"type": "input_text", "text": "Look up cus_123."}]
			}
		]
	}`)

	req := httptest.NewRequest(http.MethodPost, "/responses", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	New(cfg).handleResponses(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(completer.gotTools) != 1 || completer.gotTools[0].Name != "get_customer" || !completer.gotTools[0].InputScoped {
		t.Fatalf("additional_tools did not reach provider: %+v", completer.gotTools)
	}
	if len(completer.gotMessages) != 2 || completer.gotMessages[0].Content[0].AdditionalTools == nil || completer.gotMessages[1].Role != provider.MessageRoleUser {
		t.Fatalf("conversation input changed unexpectedly: %+v", completer.gotMessages)
	}
	if completer.gotReasoning == nil || completer.gotReasoning.Context != provider.ReasoningContextAllTurns {
		t.Fatalf("reasoning context did not reach provider: %+v", completer.gotReasoning)
	}

	var resp struct {
		Output []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v\n%s", err, rec.Body.String())
	}
	if len(resp.Output) != 1 || resp.Output[0].Type != "function_call" || resp.Output[0].Name != "get_customer" {
		t.Fatalf("function call output mismatch: %+v", resp.Output)
	}
	if resp.Output[0].Arguments != `{"customer_id":"cus_123"}` {
		t.Fatalf("function arguments = %q", resp.Output[0].Arguments)
	}
}

// TestToolSearchOutputRoundTripsToProvider verifies that a prior
// tool_search_output input item — the result codex returned to the model on a
// previous turn — passes through to the provider as a ToolResult with
// Kind=ToolSearch, the execution label preserved, and the tools[] payload
// kept verbatim so the next request can replay it to OpenAI.
func TestToolSearchOutputRoundTripsToProvider(t *testing.T) {
	const modelID = "tool-search-rt-model"

	completer := &toolSearchCompleter{
		t:     t,
		reply: provider.ToolCall{ID: "call_done", Name: "noop"},
	}

	cfg := &config.Config{Policy: noop.New()}
	cfg.RegisterCompleter(modelID, completer)

	body := []byte(`{
		"model": "` + modelID + `",
		"stream": false,
		"tools": [{"type": "tool_search", "execution": "client"}],
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "search"}]},
			{
				"type": "tool_search_call",
				"id": "tsc_prior",
				"call_id": "call_prior_ts",
				"status": "completed",
				"execution": "client",
				"arguments": {"paths":["mcp__weather__"]}
			},
			{
				"type": "tool_search_output",
				"call_id": "call_prior_ts",
				"status": "completed",
				"execution": "client",
				"tools": [
					{"type":"function","name":"get_forecast","parameters":{"type":"object"}}
				]
			},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "use it"}]}
		]
	}`)

	req := httptest.NewRequest(http.MethodPost, "/responses", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	New(cfg).handleResponses(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var sawPriorCall, sawPriorOutput bool
	for _, msg := range completer.gotMessages {
		for _, content := range msg.Content {
			if content.ToolCall != nil && content.ToolCall.ID == "call_prior_ts" {
				sawPriorCall = true
				if content.ToolCall.Kind != provider.ToolKindToolSearch {
					t.Fatalf("prior tool_search_call kind lost: %+v", *content.ToolCall)
				}
				if content.ToolCall.Execution != "client" {
					t.Fatalf("prior tool_search_call execution lost: %+v", *content.ToolCall)
				}
			}
			if content.ToolResult != nil && content.ToolResult.ID == "call_prior_ts" {
				sawPriorOutput = true
				if content.ToolResult.Kind != provider.ToolKindToolSearch {
					t.Fatalf("prior tool_search_output kind lost: %+v", *content.ToolResult)
				}
				if content.ToolResult.Execution != "client" {
					t.Fatalf("prior tool_search_output execution lost: %+v", *content.ToolResult)
				}
				if len(content.ToolResult.Payload) == 0 {
					t.Fatalf("prior tool_search_output payload empty: %+v", *content.ToolResult)
				}
				var parsed []any
				if err := json.Unmarshal(content.ToolResult.Payload, &parsed); err != nil {
					t.Fatalf("payload not valid JSON: %v: %s", err, string(content.ToolResult.Payload))
				}
				if len(parsed) != 1 {
					t.Fatalf("expected 1 tool in payload, got %+v", parsed)
				}
			}
		}
	}
	if !sawPriorCall {
		t.Fatalf("prior tool_search_call did not reach provider: %+v", completer.gotMessages)
	}
	if !sawPriorOutput {
		t.Fatalf("prior tool_search_output did not reach provider: %+v", completer.gotMessages)
	}
}

// https://developers.openai.com/api/docs/guides/tools-tool-search
// Exercise the documented Responses items through both SDK decoding and the
// public endpoint. Replay exactly what the endpoint returned, including IDs.
func TestResponsesToolSearchSpec(t *testing.T) {
	const schema = `{"type":"object","properties":{"order":{"type":"string"}},"required":["order"],"additionalProperties":false}`
	const fn = `{"type":"function","name":"status","description":"Check an order","parameters":` + schema + `,"defer_loading":true}`
	const finished = "data: " + `{"type":"response.completed","response":{"id":"resp_2","status":"completed","output":[]}}` + "\n\n"
	for _, client := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("client=%t/stream=%t", client, stream), func(t *testing.T) {
				tools := `[{"type":"tool_search"},{"type":"namespace","name":"orders","description":"Orders","tools":[{"type":"function","name":"help","parameters":{"type":"object"}},` + fn + `]}]`
				complete := func(item string) string {
					return "data: " + `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[` + item + `]}}` + "\n\n"
				}
				wires := []string{
					complete(`{"type":"function_call","id":"fc_search","call_id":"call_search","name":"search_tools","arguments":"{\"query\":\"orders\"}","status":"completed"}`),
					complete(`{"type":"function_call","id":"fc_1","name":"status","namespace":"orders","call_id":"call_order","arguments":"{\"order\":\"A1\"}","status":"completed"}`), finished,
				}
				reply := `{"type":"function_call_output","call_id":"call_order","output":"shipped"}`
				if client {
					tools = `[{"type":"tool_search","execution":"client","description":"Find order tools","parameters":` + schema + `}]`
					wires = []string{complete(`{"type":"function_call","id":"fc_search","call_id":"call_search","name":"tool_search","arguments":"{\"order\":\"A1\"}","status":"completed"}`), finished}
					reply = `{"type":"tool_search_output","execution":"client","call_id":"call_search","status":"completed","tools":[` + fn + `]}`
				}
				upstream, requests := upstreamResponder(t, wires...)
				body := fmt.Sprintf(`{"model":"test","stream":%t,"tools":%s,"input":"Check order A1"}`, stream, tools)
				raw, wire := reviewRequestBody(t, upstream, stream, body)
				if stream {
					checkSDKStream(t, wire, "completed")
				}
				var result struct {
					Output []map[string]any `json:"output"`
				}
				if err := json.Unmarshal(raw, &result); err != nil {
					t.Fatal(err)
				}
				items := result.Output
				if client {
					if len(items) != 1 || items[0]["type"] != "tool_search_call" || items[0]["execution"] != "client" || items[0]["call_id"] != "call_search" || items[0]["arguments"].(map[string]any)["order"] != "A1" {
						t.Fatalf("client search must stop for the caller: %s", raw)
					}
				} else {
					if len(items) != 3 || items[2]["type"] != "function_call" || items[2]["namespace"] != "orders" || items[2]["name"] != "status" {
						t.Fatalf("missing discovered call: %s", raw)
					}
					for i, kind := range []string{"tool_search_call", "tool_search_output"} {
						if id, present := items[i]["call_id"]; !present || id != nil || items[i]["execution"] != "server" || items[i]["type"] != kind || items[i]["status"] != "completed" {
							t.Fatalf("hosted item %d: %+v", i, items[i])
						}
					}
					if items[0]["arguments"].(map[string]any)["query"] != "orders" {
						t.Fatalf("wrong query: %v", items)
					}
					first := (*requests)[0]["tools"].([]any)
					children := first[0].(map[string]any)["tools"].([]any)
					if len(children) != 1 || children[0].(map[string]any)["name"] != "help" || first[1].(map[string]any)["name"] != "search_tools" {
						t.Fatalf("mixed namespace: %v", first)
					}
					loaded := items[1]["tools"].([]any)[0].(map[string]any)
					child := loaded["tools"].([]any)[0].(map[string]any)
					if loaded["name"] != "orders" || child["name"] != "status" || child["parameters"] == nil || child["defer_loading"] != true {
						t.Fatalf("wrong client result: %v", loaded)
					}
				}
				history, err := json.Marshal(items)
				if err != nil {
					t.Fatal(err)
				}
				body = fmt.Sprintf(`{"model":"test","tools":%s,"input":[{"role":"user","content":"Check order A1"},%s,%s]}`, tools, history[1:len(history)-1], reply)
				reviewRequestBody(t, upstream, false, body)
				last := (*requests)[len(wires)-1]
				replay := last["input"].([]any)
				for i, kind := range []string{"function_call", "function_call_output"} {
					item := replay[i+1].(map[string]any)
					if item["type"] != kind || item["call_id"] != "call_search" {
						t.Fatalf("replay mismatch: %v", replay)
					}
				}
				toolsSent := last["tools"].([]any)
				if !client {
					if replay[3].(map[string]any)["namespace"] != "orders" {
						t.Fatalf("namespace lost: %v", replay)
					}
					toolsSent = toolsSent[0].(map[string]any)["tools"].([]any)
				}
				loaded := toolsSent[len(toolsSent)-1].(map[string]any)
				if loaded["name"] != "status" || loaded["parameters"] == nil || loaded["defer_loading"] != nil {
					t.Fatalf("wrong upstream declaration: %v", loaded)
				}
			})
		}
	}
}

func TestResponsesToolSearchExecution(t *testing.T) {
	for _, execution := range []string{"", "server", "client", "invalid"} {
		tools, err := toTools([]Tool{{Type: ToolTypeToolSearch, Execution: execution}})
		if execution == "invalid" {
			if err == nil {
				t.Fatal("accepted invalid tool search execution")
			}
		} else if err != nil || len(tools) != 1 || tools[0].Kind != provider.ToolKindToolSearch || tools[0].Execution != execution {
			t.Fatalf("execution %q: %v, %v", execution, tools, err)
		}
	}
}

func TestParallelHostedSearchReplay(t *testing.T) {
	var items []InputItem
	for _, id := range []string{"one", "two"} {
		items = append(items, InputItem{Type: InputItemTypeToolSearchCall, InputToolSearchCall: &InputToolSearchCall{ID: "tsc_" + id, Execution: "server"}})
	}
	for _, id := range []string{"one", "two"} {
		items = append(items, InputItem{Type: InputItemTypeToolSearchOutput, InputToolSearchOutput: &InputToolSearchOutput{ID: "tso_" + id, Execution: "server"}})
	}
	messages, err := toMessages(items, "")
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"one", "two"} {
		if messages[0].Content[i].ToolCall.ID != id || messages[1].Content[i].ToolResult.ID != id {
			t.Fatalf("broken parallel pairing: %+v", messages)
		}
	}
}
