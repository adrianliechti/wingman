package protocol_test

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Dropping reasoning requires a separate placeholder for each function round.
func TestLiveSearchWithoutReasoning(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 90 * time.Second
	for _, wire := range []string{"responses", "anthropic"} {
		t.Run(wire, func(t *testing.T) {
			body := asyncLaunch(wire)
			body["model"] = "gemini"
			prompt := map[string]any{"role": "user", "content": "Use tool search to find lookup. Call lookup exactly once. After its result, reply with only the code."}
			tool := at(body, "tools", 0).(map[string]any)
			delete(tool, "async")
			tool["defer_loading"] = true
			search := map[string]any{"type": "tool_search"}
			path, key, output := "/v1/responses", "input", "output"
			if wire == "anthropic" {
				path, key, output = "/v1/messages", "messages", "content"
				search = map[string]any{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"}
			}
			body[key] = []any{prompt}
			body["tools"] = []any{search, tool}
			status, _, raw := post(t, local, path, body)
			requireStatus(t, status, 200, raw)
			items := object(t, raw)[output].([]any)
			var kept []any
			var id string
			var calls, results, thoughts int
			for _, item := range items {
				switch at(item, "type") {
				case "reasoning", "thinking", "redacted_thinking":
					thoughts++
					continue
				case "tool_search_call", "server_tool_use":
					calls++
				case "tool_search_output", "tool_search_tool_result":
					results++
				case "function_call", "tool_use":
					equal(t, "discovered tool", at(item, "name"), "lookup")
					id = textValue(at(item, "call_id"))
					if wire == "anthropic" {
						id = textValue(at(item, "id"))
					}
				}
				kept = append(kept, item)
			}
			if id == "" || calls == 0 || calls != results {
				t.Fatalf("incomplete hosted search: calls=%d results=%d tool id=%q", calls, results, id)
			}
			if thoughts == 0 {
				t.Fatal("no reasoning item to discard on the initial turn")
			}
			t.Logf("discarded %d reasoning items, retained %d search pairs and the lookup call", thoughts, calls)
			if wire == "anthropic" {
				body[key] = []any{prompt, map[string]any{"role": "assistant", "content": kept}, map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "Code: AZURE"}}}}
			} else {
				body[key] = append(append([]any{prompt}, kept...), map[string]any{"type": "function_call_output", "call_id": id, "output": "Code: AZURE"})
			}
			for _, b := range backends {
				t.Run("to="+b.name, func(t *testing.T) {
					reply, native := asyncStream(t, local, wire, b, body)
					checkAsyncAnswer(t, wire, reply, "AZURE")
					if !bytes.Contains(native.requestBody, []byte("search_tools")) || !bytes.Contains(native.requestBody, []byte("Loaded functions: lookup")) || bytes.Contains(native.requestBody, []byte("defer_loading")) || bytes.Contains(native.requestBody, []byte("tool_search")) {
						t.Fatalf("lost local search history on %s", b.protocol)
					}
					if b.protocol != "interactions" {
						if bytes.Contains(native.requestBody, []byte("skip_thought_signature_validator")) {
							t.Fatal("Gemini replay state leaked across providers")
						}
						return
					}
					request := object(t, native.requestBody)
					input := request["input"].([]any)
					i := slices.IndexFunc(input, func(step any) bool { return at(step, "type") == "function_call" && at(step, "id") == id })
					if i < 3 || at(input[i-1], "type") != "thought" || at(input[i-1], "signature") != "skip_thought_signature_validator" {
						t.Fatal("missing independent thought before the discovered call")
					}
					equal(t, "search call", at(input[i-3], "type"), "function_call")
					equal(t, "search function", at(input[i-3], "name"), "search_tools")
					equal(t, "search result", at(input[i-2], "type"), "function_result")
					// Negative control: resend the exact same stateless native
					// request without the placeholder that Wingman supplied.
					request["input"] = slices.Delete(input, i-1, i)
					checkMissingThought(t, request)
				})
			}
		})
	}
}

func checkMissingThought(t *testing.T, body map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://generativelanguage.googleapis.com/v1beta/interactions", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", os.Getenv("GEMINI_API_KEY"))
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 400 {
		t.Fatalf("Gemini without thought returned %d, want 400", resp.StatusCode)
	}
	message := textValue(at(object(t, raw), "error", "message"))
	if !strings.Contains(strings.ToLower(message), "signature") {
		t.Fatalf("unrelated rejection: %s", message)
	}
	t.Logf("direct Gemini negative control: HTTP %d, %s", resp.StatusCode, message)
}

// Replaying a failed local search must leave all deferred schemas hidden.
// Compare the gateway response to the very same ordinary provider generation.
func TestLiveSearchFailureReplay(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 90 * time.Second
	for _, wire := range []string{"responses", "anthropic"} {
		body := asyncLaunch(wire)
		user := map[string]any{"role": "user", "content": "Search once. If the search fails, never retry. Respond with only AMBER."}
		tool := at(body, "tools", 0).(map[string]any)
		delete(tool, "async")
		tool["defer_loading"] = true
		id := "srvtoolu_retry"
		if wire == "responses" {
			body["tools"] = []any{map[string]any{"type": "tool_search"}, tool}
			body["input"] = []any{user,
				map[string]any{"type": "tool_search_call", "execution": "server", "id": "tsc_" + id, "status": "completed", "call_id": nil, "arguments": map[string]any{"query": "query"}},
				map[string]any{"type": "tool_search_output", "execution": "server", "id": "tso_" + id, "status": "incomplete", "call_id": nil, "tools": []any{}},
			}
		} else {
			body["tools"] = []any{map[string]any{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"}, tool}
			body["messages"] = []any{user, map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "server_tool_use", "name": "tool_search_tool_regex", "id": id, "input": map[string]any{"pattern": "("}},
				map[string]any{"type": "tool_search_tool_result", "tool_use_id": id, "content": map[string]any{"type": "tool_search_tool_result_error", "error_code": "invalid_tool_input", "error_message": "Tool search failed. Invalid pattern."}},
			}}, map[string]any{"role": "user", "content": "Report the prescribed code for the failed search. No more tools."}}
		}
		for _, b := range backends {
			t.Run(wire+"/to="+b.name, func(t *testing.T) {
				reply, native := asyncStream(t, local, wire, b, body)
				checkAsyncAnswer(t, wire, reply, "AMBER")
				sent := string(native.requestBody)
				if !strings.Contains(sent, "Tool search failed.") || !strings.Contains(sent, "search_tools") || strings.Contains(sent, "lookup") || strings.Contains(sent, "defer_loading") || strings.Contains(sent, "tool_search") {
					t.Fatal("failed search revealed a hidden schema or lost the error")
				}
			})
		}
	}
}
