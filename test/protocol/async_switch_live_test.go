package protocol_test

import (
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func asyncBackends() []liveBackend {
	return []liveBackend{
		{name: "openai-responses", protocol: "responses", model: "gpt-6.3-astra"},
		{name: "anthropic", protocol: "anthropic", model: liveAnthropicModel},
		{name: "gemini", protocol: "interactions", model: liveGeminiModel},
	}
}

// Reuse each real launch for all three destinations. Only client-visible
// history crosses the switch. Compare each turn with its own native exchange,
// including when the application reports a failed job over a successful HTTP request.
func TestLiveAsyncProviderSwitch(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 90 * time.Second
	for _, wire := range []string{"responses", "anthropic"} {
		for _, source := range backends {
			t.Run(wire+"/from="+source.name, func(t *testing.T) {
				body := asyncLaunch(wire)
				reply, native := asyncStream(t, local, wire, source, body)
				id := asyncLaunchID(t, wire, source, reply, native)
				for _, destination := range backends {
					t.Run("to="+destination.name, func(t *testing.T) {
						next := maps.Clone(body)
						if wire == "responses" {
							// Switch while the original ID is open. No synthetic results are
							// placed in the client history, even on blocking backends.
							input := slices.Concat(next["input"].([]any), reply["output"].([]any))
							next["input"] = append(input, map[string]any{"role": "user", "content": "While lookup is pending, reply with just BLUE. When the result arrives, return only its code, including on failure."})
							pending, sent := asyncStream(t, local, wire, destination, next)
							checkAsyncAnswer(t, wire, pending, "BLUE")
							if destination.protocol != "responses" && !strings.Contains(string(sent.requestBody), "still running") {
								t.Fatal("blocking backend lost the pending result")
							}
							next["input"] = slices.Concat(next["input"].([]any), pending["output"].([]any))
						} else {
							next["messages"] = append(next["messages"].([]any), map[string]any{"role": "assistant", "content": reply["content"]})
						}
						for _, status := range []string{"completed", "failed"} {
							t.Run(status, func(t *testing.T) {
								final := maps.Clone(next)
								code := "SAPPHIRE"
								if status == "failed" {
									code = "AMBER"
								}
								content := fmt.Sprintf("Lookup %s. Code: %s", status, code)
								if wire == "responses" {
									final["input"] = append(slices.Clone(next["input"].([]any)), map[string]any{"type": "function_call_output", "call_id": id, "output": content})
								} else {
									final["messages"] = append(slices.Clone(next["messages"].([]any)), map[string]any{"role": "user", "content": []any{
										map[string]any{"type": "tool_result", "tool_use_id": id, "content": "A result arrived."},
										map[string]any{"type": "tool_result", "tool_use_id": "toolu_lookup", "status": status, "content": content},
									}})
								}
								answer, sent := asyncStream(t, local, wire, destination, final)
								checkAsyncAnswer(t, wire, answer, code)
								checkAsyncReplay(t, wire, destination, id, status, code, sent)
							})
						}
					})
				}
			})
		}
	}
}

func asyncLaunch(wire string) map[string]any {
	schema := map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	if wire == "responses" {
		return map[string]any{
			"input":             []any{map[string]any{"role": "user", "content": "Call lookup exactly once. When its result arrives, reply with only its code, including on failure."}},
			"tools":             []any{map[string]any{"type": "function", "name": "lookup", "description": "Look up the code.", "parameters": schema, "async": true}},
			"max_output_tokens": 1024, "reasoning": map[string]any{"effort": "low"}, "include": []string{"reasoning.encrypted_content"},
		}
	}
	return map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "While lookup is running, call wait once. When lookup completes or fails, report only the code in its result. Never retry."},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_lookup", "name": "lookup", "input": map[string]any{}}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_lookup", "status": "running", "content": "Started."}}},
		},
		"tools": []any{
			map[string]any{"name": "lookup", "description": "Look up the code.", "input_schema": schema},
			map[string]any{"type": "wait_20261101", "name": "wait", "max_wait_seconds": 5},
		},
		"max_tokens": 1024, "output_config": map[string]any{"effort": "low"},
	}
}

func asyncStream(t *testing.T, local *httptest.Server, wire string, b liveBackend, body map[string]any) (map[string]any, capturedResponse) {
	t.Helper()
	path := "/v1/responses"
	if wire == "anthropic" {
		path = "/v1/messages"
	}
	body = maps.Clone(body)
	body["model"], body["stream"] = b.name, true
	b.capture.reset()
	status, headers, raw := post(t, local, path, body)
	requireStatus(t, status, 200, raw)
	requireType(t, headers, "text/event-stream")
	native := b.capture.only(t)
	requireStatus(t, native.status, 200, native.body)
	want := readReference(t, b.protocol, strings.Contains(native.contentType, "text/event-stream"), native.body)
	got := readReference(t, wire, true, raw)
	t.Logf("%s -> %s: native and gateway tokens in/out/cache/reasoning %d/%d/%d/%d vs %d/%d/%d/%d, finish %s vs %s, calls %v, text %q", wire, b.model, want.input, want.output, want.cached, want.reasoning, got.input, got.output, got.cached, got.reasoning, want.finish, got.finish, got.calls, got.text)
	compareGeneration(t, "async", want, got)
	if wire == "anthropic" {
		reply, _, _, _ := anthropicFieldMessage(t, raw)
		return reply, native
	}
	var reply map[string]any
	var completeCall map[string]any
	for _, event := range frames(t, raw) {
		if reply != nil {
			t.Fatal("event after response.completed")
		}
		switch event.Event {
		case "response.output_item.done":
			if at(event.Data, "item", "type") == "function_call" {
				completeCall = event.Data["item"].(map[string]any)
			}
		case "response.completed":
			reply = event.Data["response"].(map[string]any)
		}
	}
	if len(got.calls) > 0 {
		call := singleToolItem(t, reply, "output", "function_call")
		compareExactFields(t, "dispatch item vs terminal call", call, completeCall)
	}
	return reply, native
}

func asyncLaunchID(t *testing.T, wire string, source liveBackend, reply map[string]any, native capturedResponse) string {
	t.Helper()
	var id string
	if wire == "responses" {
		call := singleToolItem(t, reply, "output", "function_call")
		equal(t, "lookup", call["name"], "lookup")
		equal(t, "client async", call["async"], true)
		id = textValue(call["call_id"])
	} else {
		call := singleToolItem(t, reply, "content", "tool_use")
		equal(t, "wait", call["name"], "wait")
		id = textValue(call["id"])
	}
	switch source.protocol {
	case "responses":
		equal(t, "upstream call ID", id, nativeResponsesCall(t, native)["call_id"])
	case "anthropic":
		message, _, _, _ := anthropicFieldMessage(t, native.body)
		equal(t, "upstream tool use ID", id, singleToolItem(t, message, "content", "tool_use")["id"])
	case "interactions":
		var original string
		for _, f := range frames(t, native.body) {
			if at(f.Data, "step", "type") == "function_call" {
				original = textValue(at(f.Data, "step", "id"))
			}
		}
		equal(t, "upstream function ID", id, original)
	}
	return id
}

func checkAsyncAnswer(t *testing.T, wire string, reply map[string]any, word string) {
	t.Helper()
	result := referenceJSON(t, wire, reply)
	if result.finish != "end_turn" || len(result.calls) != 0 || !strings.Contains(strings.ToUpper(result.text), word) {
		t.Fatalf("expected %s with no repeat calls, got %+v", word, result)
	}
}

func checkAsyncReplay(t *testing.T, wire string, b liveBackend, id, status, code string, sent capturedResponse) {
	t.Helper()
	if strings.Count(string(sent.requestBody), code) != 1 {
		t.Fatalf("missing or duplicated %s result", status)
	}
	request := object(t, sent.requestBody)
	// Every target gets one paired result for each Messages call.
	calls, results := map[string]string{}, map[string][]map[string]any{}
	var items []any
	if b.protocol == "anthropic" {
		for _, m := range request["messages"].([]any) {
			blocks, _ := at(m, "content").([]any)
			items = append(items, blocks...)
		}
	} else {
		items = request["input"].([]any)
	}
	for _, raw := range items {
		item := raw.(map[string]any)
		key := textValue(item["call_id"])
		switch item["type"] {
		case "tool_use", "function_call":
			if key == "" {
				key = textValue(item["id"])
			}
			if _, seen := calls[key]; seen || key == "" {
				t.Fatal("missing or duplicated upstream call ID")
			}
			calls[key] = textValue(item["name"])
			if b.protocol == "responses" && wire == "responses" {
				equal(t, "async on replay", item["async"], true)
			}
		case "tool_result", "function_result", "function_call_output":
			if key == "" {
				key = textValue(item["tool_use_id"])
			}
			if calls[key] == "" {
				t.Fatal("orphan upstream result")
			}
			results[key] = append(results[key], item)
		}
	}
	jobID := id
	if wire == "anthropic" {
		jobID = "toolu_lookup"
		equal(t, "wait ID", calls[id], "wait")
		equal(t, "wait result count", len(results[id]), 1)
	}
	equal(t, "lookup ID", calls[jobID], "lookup")
	equal(t, "lookup result count", len(results[jobID]), 1)
	if wire == "anthropic" && status == "failed" {
		if b.protocol != "responses" {
			equal(t, "native failure flag", results[jobID][0]["is_error"], true)
		}
		if !strings.Contains(string(sent.requestBody), "[failed]") {
			t.Fatal("missing failure marker on paired output")
		}
	}
}

// Send the same invalid parameter through each real SDK. The error must be
// returned before SSE starts, even for a streaming request. On matching APIs
// compare every field; across APIs retain the message in the client's format.
func TestLiveAsyncProviderErrors(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 60 * time.Second
	for _, wire := range []string{"responses", "anthropic"} {
		for _, b := range backends {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/to=%s/stream=%t", wire, b.name, stream), func(t *testing.T) {
					body := asyncLaunch(wire)
					body["model"], body["stream"] = b.name, stream
					path, field := "/v1/responses", "parameters"
					if wire == "anthropic" {
						path, field = "/v1/messages", "input_schema"
					}
					schema := at(body, "tools", 0, field).(map[string]any)
					schema["properties"] = map[string]any{"bad": map[string]any{"type": "invalid_schema_type"}}
					b.capture.reset()
					status, headers, raw := post(t, local, path, body)
					native := b.capture.only(t)
					requireStatus(t, status, 400, raw)
					requireType(t, headers, "application/json")
					var want map[string]any
					if b.protocol == "responses" && native.status == 200 {
						// Responses can reject the schema in the first SSE frame.
						// Wingman has not committed a response yet and can send HTTP 400.
						events := frames(t, native.body)
						equal(t, "native event count", len(events), 1)
						equal(t, "native event", events[0].Event, "error")
						frame := exactObject(t, []byte(events[0].Raw))
						equal(t, "native error type", frame["type"], "error")
						want = map[string]any{"error": frame["error"]}
					} else {
						requireStatus(t, native.status, 400, native.body)
						want = exactObject(t, native.body)
					}
					got := exactObject(t, raw)
					message := textValue(at(want, "error", "message"))
					switch b.protocol {
					case "responses":
						equal(t, "schema error code", at(want, "error", "code"), "invalid_function_parameters")
						equal(t, "schema error parameter", at(want, "error", "param"), "tools[0].parameters")
					case "anthropic":
						equal(t, "schema error type", at(want, "error", "type"), "invalid_request_error")
					case "interactions":
						equal(t, "schema error code", at(want, "error", "code"), "invalid_request")
					}
					if !strings.Contains(message, "invalid_schema_type") && !strings.Contains(message, "input_schema") {
						t.Fatalf("unexpected native error: %v", want)
					}
					t.Logf("%s HTTP %d -> %s HTTP %d, native type=%v status=%v code=%v param=%v, client type=%v, message=%q", b.model, native.status, wire, status, at(want, "error", "type"), at(want, "error", "status"), at(want, "error", "code"), at(want, "error", "param"), at(got, "error", "type"), message)
					if wire == b.protocol {
						if wire == "anthropic" {
							if native.requestID == "" {
								t.Fatal("missing upstream request id")
							}
							equal(t, "request id", headers.Get("Request-Id"), native.requestID)
						}
					} else {
						want = map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": message}}
						if wire == "anthropic" {
							want["type"] = "error"
						}
					}
					compareExactFields(t, "error envelope", want, got)
				})
			}
		}
	}
}

// The Responses guide defines wait_for_tasks as a client-owned synchronous
// function. The model selects handles. Receipts still use API call IDs.
func TestLiveResponsesWaitForTasks(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 90 * time.Second
	for _, b := range backends {
		t.Run("from="+b.name, func(t *testing.T) {
			body := waitForTasksRequest()
			answer, up := asyncStream(t, local, "responses", b, body)
			item := singleToolItem(t, answer, "output", "function_call")
			equal(t, "wait name", item["name"], "wait_for_tasks")
			if item["async"] == true {
				t.Fatal("wait call is async")
			}
			args := object(t, []byte(textValue(item["arguments"])))
			equal(t, "selected handle", at(args, "task_handles", 0), "orchid_1")
			if len(args["task_handles"].([]any)) != 1 {
				t.Fatal("unexpected handle count")
			}
			waitID := textValue(item["call_id"])
			if waitID == "" || !strings.Contains(string(up.body), waitID) {
				t.Fatal("lost wait ID")
			}
			for _, dest := range backends {
				for _, receipt := range []string{"SAPPHIRE", "AMBER"} {
					t.Run("to="+dest.name+"/"+receipt, func(t *testing.T) {
						next := maps.Clone(body)
						status := "completed"
						if receipt == "AMBER" {
							status = "failed"
						}
						next["input"] = append(slices.Clone(body["input"].([]any)), item,
							map[string]any{"type": "function_call_output", "call_id": "call_lookup", "output": status + " receipt " + receipt},
							map[string]any{"type": "function_call_output", "call_id": waitID, "output": "orchid_1 resolved"})
						result, replay := asyncStream(t, local, "responses", dest, next)
						checkAsyncAnswer(t, "responses", result, receipt)
						checkWaitReplay(t, replay.requestBody, waitID, receipt)
					})
				}
			}
		})
	}
}
