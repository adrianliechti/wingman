package protocol_test

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
)

// Rejected client histories must not start a new generation on a different
// provider. The live version establishes the status and category directly
// with the originating API, once per malformed input.
func TestAsyncValidationAcrossProviders(t *testing.T) { checkAsyncValidation(t, false) }

func TestLiveAsyncValidationAcrossProviders(t *testing.T) {
	referenceLive(t, "OPENAI_API_KEY", "ANTHROPIC_API_KEY")
	checkAsyncValidation(t, true)
}

func checkAsyncValidation(t *testing.T, live bool) {
	cfg := &config.Config{Policy: noop.New()}
	drivers := map[string]*exchange{}
	for _, b := range asyncBackends() {
		backend := target(b.name)
		backend.model = b.model
		drivers[b.name] = scripted(t, backend, "text")
		cfg.RegisterCompleter(b.name, drivers[b.name])
	}
	local := configuredGateway(t, cfg)
	for _, tc := range []struct{ wire, scenario string }{
		{"responses", "invalid-async-type"},
		{"responses", "missing-output-id"},
		{"responses", "invalid-search-execution"},
		{"anthropic", "wait-missing"},
		{"anthropic", "wait-limit"},
		{"anthropic", "wait-running"},
		{"anthropic", "status-and-is-error"},
		{"anthropic", "duplicate-progress"},
		{"anthropic", "already-final"},
		{"anthropic", "running-reference"},
		{"anthropic", "late-reference"},
	} {
		t.Run(tc.wire+"/"+tc.scenario, func(t *testing.T) {
			body := asyncLaunch(tc.wire)
			path := "/v1/responses"
			if tc.wire == "responses" {
				body["model"] = "gpt-6.3-astra"
				body["store"] = false
				switch tc.scenario {
				case "invalid-async-type":
					at(body, "tools", 0).(map[string]any)["async"] = []any{}
				case "invalid-search-execution":
					body["tools"] = []any{map[string]any{"type": "tool_search", "execution": "bad"}}
				case "missing-output-id":
					body["input"] = append(body["input"].([]any),
						map[string]any{"type": "function_call", "name": "lookup", "call_id": "call_lookup", "arguments": "{}", "async": true},
						map[string]any{"type": "function_call_output", "output": "Done."})
				}
			} else {
				path = "/v1/messages"
				body["model"] = liveAnthropicModel
				tools := body["tools"].([]any)
				history := body["messages"].([]any)
				running := at(body, "messages", 2, "content", 0).(map[string]any)
				reference := []any{map[string]any{"type": "tool_reference", "tool_name": "lookup"}}
				switch tc.scenario {
				case "wait-missing":
					body["tools"] = tools[:1]
				case "wait-limit":
					tools[1].(map[string]any)["max_wait_seconds"] = 0
				case "wait-running":
					at(body, "messages", 1, "content", 0).(map[string]any)["name"] = "wait"
				case "status-and-is-error":
					running["is_error"] = false
				case "duplicate-progress":
					history[2].(map[string]any)["content"] = []any{running, running}
				case "running-reference":
					running["content"] = reference
				case "late-reference", "already-final":
					final := maps.Clone(running)
					final["status"], final["content"] = "completed", "Done."
					if tc.scenario == "late-reference" {
						final["content"] = reference
					} else {
						running["status"] = "completed"
					}
					body["messages"] = append(history, map[string]any{"role": "assistant", "content": "Still working."}, map[string]any{"role": "user", "content": []any{final}})
				}
			}
			if live {
				code, raw := directAsyncRequest(t, tc.wire, path, body)
				requireStatus(t, code, 400, raw)
				err := object(t, raw)
				equal(t, "direct type", at(err, "error", "type"), "invalid_request_error")
				t.Logf("direct HTTP %d code=%v param=%v: %s", code, at(err, "error", "code"), at(err, "error", "param"), at(err, "error", "message"))
			}
			for _, b := range asyncBackends() {
				t.Run("to="+b.name, func(t *testing.T) {
					body["model"] = b.name
					for _, stream := range []bool{false, true} {
						drivers[b.name].request.Store(nil)
						body["stream"] = stream
						code, headers, raw := post(t, local, path, body)
						requireStatus(t, code, 400, raw)
						requireType(t, headers, "application/json")
						got := object(t, raw)
						equal(t, "validation category", at(got, "error", "type"), "invalid_request_error")
						switch tc.scenario {
						case "missing-output-id":
							equal(t, "missing ID parameter", at(got, "error", "param"), "input")
						case "invalid-search-execution":
							equal(t, "execution parameter", at(got, "error", "param"), "tools[0].execution")
							equal(t, "execution error code", at(got, "error", "code"), "invalid_value")
						}
						if live && !stream {
							t.Logf("gateway HTTP %d code=%v param=%v: %s", code, at(got, "error", "code"), at(got, "error", "param"), at(got, "error", "message"))
						}
						if tc.wire == "anthropic" {
							equal(t, "envelope", got["type"], "error")
						}
						if textValue(at(got, "error", "message")) == "" || drivers[b.name].request.Load() != nil {
							t.Fatal("expected a local validation error without upstream dispatch")
						}
					}
				})
			}
		})
	}
}

func directAsyncRequest(t *testing.T, wire, path string, body map[string]any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	base := "https://api.openai.com"
	if wire == "anthropic" {
		base = "https://api.anthropic.com"
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if wire == "anthropic" {
		req.Header.Set("x-api-key", os.Getenv("ANTHROPIC_API_KEY"))
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+os.Getenv("OPENAI_API_KEY"))
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func TestResponsesNamedOutputDoesNotCloseAsyncCall(t *testing.T) {
	cfg := &config.Config{Policy: noop.New()}
	b := asyncBackends()[0]
	backend := target(b.name)
	backend.model = b.model
	upstream := scripted(t, backend, "text")
	cfg.RegisterCompleter(b.name, upstream)
	local := configuredGateway(t, cfg)
	body := asyncLaunch("responses")
	body["model"] = b.name
	body["input"] = append(body["input"].([]any),
		map[string]any{"type": "function_call", "name": "lookup", "call_id": "call_lookup", "arguments": "{}", "async": true},
		map[string]any{"type": "function_call_output", "name": "lookup", "namespace": "other", "output": "Unrelated output."})
	status, _, raw := post(t, local, "/v1/responses", body)
	requireStatus(t, status, 200, raw)
	result := singleNamedOutput(t, upstream.body(t))
	equal(t, "name", result["name"], "lookup")
	equal(t, "namespace", result["namespace"], "other")
	if _, ok := result["call_id"]; ok {
		t.Fatal("a named output was assigned a call ID")
	}
}

func singleNamedOutput(t *testing.T, request map[string]any) map[string]any {
	t.Helper()
	var result map[string]any
	for _, item := range request["input"].([]any) {
		if at(item, "type") == "function_call_output" {
			if result != nil {
				t.Fatal("duplicated function output")
			}
			result = item.(map[string]any)
		}
	}
	if result == nil {
		t.Fatal("missing named output")
	}
	return result
}
