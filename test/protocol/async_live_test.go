package protocol_test

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// PROTOCOL_REFERENCE_LIVE=1 go test ./test/protocol -run TestLiveAsyncCompleters -count=1 -v
// Two or three generations per route. Compare the actual native exchange against
// Wingman for the same generation, then replay the IDs returned to the client.
func TestLiveAsyncCompleters(t *testing.T) {
	openai := liveBackend{name: "openai-responses", protocol: "responses", model: "gpt-6.3-astra"}
	claude := liveBackend{name: "anthropic", protocol: "anthropic", model: liveAnthropicModel}
	gemini := liveBackend{name: "gemini", protocol: "interactions", model: liveGeminiModel}
	for _, tc := range []struct {
		name, wire, key string
		backend         liveBackend
	}{
		{"openai-responses", "responses", "OPENAI_API_KEY", openai},
		{"anthropic", "anthropic", "ANTHROPIC_API_KEY", claude},
		{"gemini", "responses", "GEMINI_API_KEY", gemini},
		{"responses-to-claude", "responses", "ANTHROPIC_API_KEY", claude},
		{"messages-to-openai", "anthropic", "OPENAI_API_KEY", openai},
		{"messages-to-gemini", "anthropic", "GEMINI_API_KEY", gemini},
	} {
		t.Run(tc.name, func(t *testing.T) {
			referenceLive(t, tc.key)
			backends := []liveBackend{tc.backend}
			local := configuredGateway(t, configureReferenceBackends(t, backends))
			local.Client().Timeout = 60 * time.Second
			b := backends[0]
			path := "/v1/responses"
			if tc.wire == "anthropic" {
				path = "/v1/messages"
			}
			t.Logf("%s -> %s (%s)", path, b.model, b.protocol)
			run := func(body map[string]any, word string) (map[string]any, capturedResponse) {
				t.Helper()
				b.capture.reset()
				status, _, raw := post(t, local, path, body)
				requireStatus(t, status, 200, raw)
				native := b.capture.only(t)
				requireStatus(t, native.status, 200, native.body)
				want := readReference(t, b.protocol, strings.Contains(native.contentType, "text/event-stream"), native.body)
				got := readReference(t, tc.wire, false, raw)
				if !want.done || !got.done || got.finish != want.finish || !slices.Equal(got.calls, want.calls) || got.text != want.text {
					t.Fatalf("native and gateway differ: native=%+v gateway=%+v", want, got)
				}
				if word != "" && !strings.Contains(strings.ToUpper(got.text), word) {
					t.Fatalf("expected %s in %q", word, got.text)
				}
				t.Logf("%s, calls=%v, text=%q", got.finish, got.calls, got.text)
				return object(t, raw), native
			}
			schema := map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
			prompt := map[string]any{"role": "user", "content": "Call lookup exactly once. Once its result arrives reply with only the code."}
			if tc.wire == "responses" {
				checkResponsesLookup(t, b, prompt, schema, run)
			} else {
				checkRunningTool(t, b, schema, run)
			}
		})
	}
}

type runToolRequest func(map[string]any, string) (map[string]any, capturedResponse)

func checkResponsesLookup(t *testing.T, b liveBackend, prompt, schema map[string]any, run runToolRequest) {
	t.Helper()
	tool := map[string]any{"type": "function", "name": "lookup", "description": "Look up the code.", "parameters": schema, "async": true}
	body := map[string]any{"model": b.name, "input": []any{prompt}, "max_output_tokens": 1024, "tools": []any{tool}}
	reply, native := run(body, "")
	call := singleToolItem(t, reply, "output", "function_call")
	equal(t, "lookup name", call["name"], "lookup")
	equal(t, "gateway async", call["async"], true)
	switch b.protocol {
	case "responses":
		equal(t, "async declaration", at(object(t, native.requestBody), "tools", 0, "async"), true)
		original := nativeResponsesCall(t, native)
		equal(t, "native async", original["async"], true)
		equal(t, "original call ID", call["call_id"], original["call_id"])
	case "anthropic":
		message, _, _, _ := anthropicFieldMessage(t, native.body)
		equal(t, "tool_use to function_call ID", call["call_id"], singleToolItem(t, message, "content", "tool_use")["id"])
	}
	history := append([]any{prompt}, reply["output"].([]any)...)
	// An async call need not include text. Ask an independent question
	// in a fresh turn while the original ID is still outstanding.
	history = append(history, map[string]any{"role": "user", "content": "While lookup is still pending, reply with just BLUE. When lookup finishes, still return its code."})
	body["input"] = history
	pending, inFlight := run(body, "BLUE")
	if b.protocol != "responses" && !strings.Contains(string(inFlight.requestBody), "still running") {
		t.Fatal("missing pending tool state")
	}
	history = append(history, pending["output"].([]any)...)
	body["input"] = append(history, map[string]any{"type": "function_call_output", "call_id": call["call_id"], "output": "Code: SAPPHIRE"})
	final, replay := run(body, "SAPPHIRE")
	if b.protocol == "responses" {
		request := object(t, replay.requestBody)
		item := singleToolItem(t, request, "input", "function_call")
		equal(t, "replayed async", item["async"], true)
		equal(t, "replayed call ID", item["call_id"], call["call_id"])
		equal(t, "final result ID", singleToolItem(t, request, "input", "function_call_output")["call_id"], call["call_id"])
	}
	if b.protocol == "anthropic" {
		messages := object(t, replay.requestBody)["messages"].([]any)
		equal(t, "function_call_output to tool_result ID", at(messages[2], "content", 0, "tool_use_id"), call["call_id"])
	}
	if got := referenceJSON(t, "responses", final); len(got.calls) != 0 {
		t.Fatalf("unexpected repeat after final result: %v", got.calls)
	}
}

func nativeResponsesCall(t *testing.T, native capturedResponse) map[string]any {
	t.Helper()
	for _, f := range frames(t, native.body) {
		if f.Data["type"] == "response.completed" {
			snapshot, _ := f.Data["response"].(map[string]any)
			return singleToolItem(t, snapshot, "output", "function_call")
		}
	}
	t.Fatal("missing native response.completed")
	return nil
}

func checkRunningTool(t *testing.T, b liveBackend, schema map[string]any, run runToolRequest) {
	t.Helper()
	history := []any{
		map[string]any{"role": "user", "content": "When lookup is running, call wait once. Once lookup finishes, reply with only the code."},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_lookup", "name": "lookup", "input": map[string]any{}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_lookup", "status": "running", "content": "Started."}}},
	}
	body := map[string]any{"model": b.name, "messages": history, "max_tokens": 1024, "tools": []any{
		map[string]any{"name": "lookup", "description": "Look up the code.", "input_schema": schema},
		map[string]any{"type": "wait_20261101", "name": "wait", "max_wait_seconds": 5},
	}}
	reply, native := run(body, "")
	request := object(t, native.requestBody)
	wait := singleToolItem(t, reply, "content", "tool_use")
	equal(t, "wait call", wait["name"], "wait")
	if b.protocol == "anthropic" {
		equal(t, "wait declaration", at(request, "tools", 1, "type"), "wait_20261101")
		equal(t, "progress", at(request, "messages", 2, "content", 0, "status"), "running")
		message, _, _, _ := anthropicFieldMessage(t, native.body)
		equal(t, "native wait ID", singleToolItem(t, message, "content", "tool_use")["id"], wait["id"])
	} else {
		equal(t, "emulated wait", at(request, "tools", 1, "name"), "wait")
		if !strings.Contains(string(native.requestBody), "still running") || strings.Contains(string(native.requestBody), "wait_20261101") {
			t.Fatal("running tool and wait were not adapted")
		}
		if b.protocol == "responses" {
			equal(t, "wait call ID", nativeResponsesCall(t, native)["call_id"], wait["id"])
		}
	}
	body["messages"] = append(history, map[string]any{"role": "assistant", "content": reply["content"]},
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": wait["id"], "content": "Ready."},
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_lookup", "status": "completed", "content": "Code: SAPPHIRE"},
		}})
	final, replay := run(body, "SAPPHIRE")
	equal(t, "final stop", final["stop_reason"], "end_turn")
	if b.protocol == "anthropic" {
		equal(t, "late result ID", at(object(t, replay.requestBody), "messages", 4, "content", 1, "tool_use_id"), "toolu_lookup")
	} else if strings.Count(string(replay.requestBody), "SAPPHIRE") != 1 {
		t.Fatal("lost or duplicated late result")
	}
}

func singleToolItem(t *testing.T, reply map[string]any, key, kind string) map[string]any {
	t.Helper()
	var call map[string]any
	items, _ := reply[key].([]any)
	for _, item := range items {
		if at(item, "type") == kind {
			if call != nil {
				t.Fatalf("multiple %s items", kind)
			}
			call = item.(map[string]any)
		}
	}
	id := "call_id"
	if kind == "tool_use" {
		id = "id"
	}
	if textValue(call[id]) == "" {
		t.Fatalf("missing %s or %s", kind, id)
	}
	return call
}
