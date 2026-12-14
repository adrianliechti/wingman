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

// Some clients keep tool items and discard reasoning. Search signatures
// authenticate only their own steps. A later call needs its own thought.
// Exercise real HTTP clients, including a switch away from Gemini.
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
					if b.protocol != "interactions" {
						if bytes.Contains(native.requestBody, []byte("wmts_")) || bytes.Contains(native.requestBody, []byte("skip_thought_signature_validator")) {
							t.Fatal("Gemini replay state leaked across providers")
						}
						resultType := "tool_search_output"
						if b.protocol == "anthropic" {
							resultType = "tool_search_tool_result"
						}
						if !bytes.Contains(native.requestBody, []byte(resultType)) {
							t.Fatalf("lost hosted history in %s request", b.protocol)
						}
						return
					}
					request := object(t, native.requestBody)
					input := request["input"].([]any)
					i := slices.IndexFunc(input, func(step any) bool { return at(step, "type") == "function_call" && at(step, "id") == id })
					if i < 3 || at(input[i-1], "type") != "thought" || at(input[i-1], "signature") != "skip_thought_signature_validator" {
						t.Fatal("missing independent thought before the discovered call")
					}
					for _, step := range input {
						switch at(step, "type") {
						case "tool_search_call", "tool_search_result":
							if textValue(at(step, "signature")) == "" {
								t.Fatal("hosted signature lost")
							}
						}
					}
					equal(t, "search call before thought", at(input[i-3], "type"), "tool_search_call")
					equal(t, "search result before thought", at(input[i-2], "type"), "tool_search_result")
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
