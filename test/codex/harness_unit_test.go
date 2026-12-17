package codex

import (
	"crypto/rand"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/test/harness"
	"github.com/adrianliechti/wingman/test/harness/cliweb"
)

// Exercise the real CLI and generated config against a scripted local API.
// This test never calls a paid provider and skips if Codex is absent.
func TestCodexOffline(t *testing.T) {
	binary := codexBinary(t, false)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/responses" {
			t.Errorf("unexpected upstream request: %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
			return
		}
		if req.Header.Get("Authorization") != "Bearer test" || req.Header.Get("Content-Encoding") != "" {
			t.Error("proxy must replace dummy credentials and the CLI must send uncompressed requests")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		u := harness.NewResponsesStream("gpt-5.4-mini")
		u.Message("msg_fixture", "", "WINGMAN_E2E_OK")
		io.WriteString(w, u.Finish("completed", nil))
	}))
	t.Cleanup(upstream.Close)
	actual, exchanges, _ := runCodex(t, binary, harness.Endpoint{Name: "offline", BaseURL: upstream.URL + "/v1", APIKey: "test"}, "gpt-5.4-mini", "Reply with exactly WINGMAN_E2E_OK. Do not use tools.", "")
	if actual != (outcome{Answer: "WINGMAN_E2E_OK"}) {
		t.Errorf("unexpected CLI outcome: %+v", actual)
	}
	checkExchanges(t, exchanges, "gpt-5.4-mini")
}

func TestCodexOfflineReadEdit(t *testing.T) {
	binary := codexBinary(t, false)
	input := "fixture-" + rand.Text() + "\n"
	patch := "*** Begin Patch\n*** Update File: output.txt\n@@\n-REPLACE_ME\n+" + strings.TrimSpace(input) + "\n*** End Patch"
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var request struct {
			Tools []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"tools"`
			Input []map[string]any `json:"input"`
		}
		if err := json.UnmarshalRead(req.Body, &request); err != nil {
			t.Error(err)
		}
		toolTypes := map[string]string{}
		for _, tool := range request.Tools {
			toolTypes[tool.Name] = tool.Type
		}
		if toolTypes["exec_command"] != "function" || toolTypes["apply_patch"] != "custom" {
			t.Errorf("required CLI tools are missing for a custom model: %v", toolTypes)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		u := harness.NewResponsesStream("wingman-fixture")
		calls++
		switch calls {
		case 1:
			u.Call("fc_read", "call_exec_command", "exec_command", `{"cmd":"cat input.txt output.txt"}`)
		case 2:
			found := false
			for _, item := range request.Input {
				if item["type"] == "function_call_output" && item["call_id"] == "call_exec_command" {
					output, _ := item["output"].(string)
					found = strings.Contains(output, input)
				}
			}
			if !found {
				t.Error("Codex did not return the actual file contents")
			}
			u.CustomCall("ct_patch", "call_apply_patch", "apply_patch", patch)
		case 3:
			u.Message("msg_fixture", "", "WINGMAN_E2E_OK")
		default:
			t.Errorf("unexpected extra CLI request %d", calls)
			return
		}
		io.WriteString(w, u.Finish("completed", nil))
	}))
	t.Cleanup(upstream.Close)
	actual, exchanges, fixture := runCodex(t, binary, harness.Endpoint{Name: "offline", BaseURL: upstream.URL + "/v1", APIKey: "test"}, "wingman-fixture", "Read input.txt and update output.txt with apply_patch.", input)
	if actual != (outcome{Answer: "WINGMAN_E2E_OK", Read: true, Edited: true}) {
		t.Errorf("unexpected CLI outcome: %+v", actual)
	}
	tools := checkExchanges(t, exchanges, "wingman-fixture")
	if !reflect.DeepEqual(tools, map[string]bool{"exec_command": true, "apply_patch": true}) {
		t.Errorf("unexpected tool calls: %v", tools)
	}
	data, err := os.ReadFile(filepath.Join(fixture, "output.txt"))
	if err != nil || string(data) != input {
		t.Errorf("Codex did not apply the edit: %q, %v", data, err)
	}
}

func TestValidateStream(t *testing.T) {
	stream := func(emit func(*harness.ResponsesStream)) string {
		u := harness.NewResponsesStream("wingman-fixture")
		emit(u)
		return u.Finish("completed", nil)
	}
	text := stream(func(u *harness.ResponsesStream) { u.Message("msg", "", "hello") })
	custom := stream(func(u *harness.ResponsesStream) {
		u.CustomCall("ct", "call_patch", "apply_patch", "*** Begin Patch\n*** End Patch")
	})
	command := func(args string) string {
		return stream(func(u *harness.ResponsesStream) { u.Call("fc", "call_exec_command", "exec_command", args) })
	}
	tool := command(`{"cmd":"cat input.txt"}`)
	done := strings.Index(tool, "event: response.function_call_arguments.done")
	closed := strings.Index(tool, "event: response.output_item.done")
	final := strings.Index(tool, "event: response.completed")
	for _, tc := range []struct {
		name, stream string
		valid        bool
	}{
		{"text", text, true},
		{"function_tool", tool, true},
		{"custom_tool", custom, true},
		{"malformed_tool_json", command(`{"cmd":`), false},
		{"mismatched_tool_input", strings.Replace(tool, `"delta":"{\"cmd\":\"cat input.txt\"}"`, `"delta":"{}"`, 1), false},
		{"missing_args_done", tool[:done] + tool[closed:], false},
		{"duplicate_args_done", tool[:done] + tool[done:closed] + tool[done:], false},
		{"changed_args_done", tool[:done] + strings.Replace(tool[done:], "cat input.txt", "cat other.txt", 1), false},
		{"changed_final_input", tool[:final] + strings.Replace(tool[final:], "cat input.txt", "cat other.txt", 1), false},
		{"changed_final_call_id", tool[:final] + strings.Replace(tool[final:], "call_exec_command", "other_call", 1), false},
		{"missing_completion", strings.Split(text, "event: response.completed")[0], false},
		{"duplicate_completion", text + text, false},
		{"missing_usage", strings.Replace(text, `"output_tokens":`, `"other":`, 1), false},
		{"unopened_item", tool[:closed] + strings.Replace(tool[closed:], `"output_index":0`, `"output_index":1`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateStream(tc.stream)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t, error=%v", tc.valid, err)
			}
		})
	}
}

// The live-mode flag alone only proves Codex declares web_search. Require
// the CLI to consume an actual hosted item and the answer that follows it.
func TestCodexOfflineWebSearch(t *testing.T) {
	binary := codexBinary(t, false)
	const model = "gpt-6.3-astra"
	for _, tc := range []struct{ status, want string }{{"completed", "SAPPHIRE"}, {"failed", "AMBER"}} {
		t.Run(tc.status, func(t *testing.T) {
			endpoint := cliweb.New(t, model, tc.status == "failed")
			result, exchanges, _, events := runCodexWithOptions(t, binary, endpoint, model, "Search for orchid and report the receipt.", "", codexRunOptions{webSearch: "live"})
			checkExchanges(t, exchanges, model)
			if result.Answer != tc.want || !slices.ContainsFunc(events, func(e cliEvent) bool { return e.Type == "item.completed" && e.Item.Type == "web_search" }) {
				t.Errorf("expected a completed web search and %q, got %q", tc.want, result.Answer)
			}
			if len(exchanges) != 1 {
				t.Fatalf("expected a single Responses stream, got %d", len(exchanges))
			}
			frames, err := harness.ParseSSE(strings.NewReader(exchanges[0].Response))
			if err != nil {
				t.Fatal(err)
			}
			for _, frame := range frames {
				item, _ := frame.Data["item"].(map[string]any)
				if frame.Event == "response.output_item.done" && item["type"] == "web_search_call" && item["status"] == tc.status {
					return
				}
			}
			t.Errorf("missing web_search_call with status %s", tc.status)
		})
	}
}

func TestValidateDeclaredCall(t *testing.T) {
	ns := declaration{Type: "namespace", Name: "functions", Tools: []declaration{{Type: "custom", Name: "exec"}}}
	ordinary := declaration{Type: "function", Name: "exec"}
	for _, tc := range []struct {
		name, kind, namespace string
		tools                 []declaration
		valid                 bool
	}{
		{"lost custom input", "function_call", "", []declaration{ns}, false},
		{"custom", "custom_tool_call", "functions", []declaration{ns}, true},
		{"explicit namespace", "function_call", "functions", []declaration{ns, ordinary}, false},
		{"top level wins", "function_call", "", []declaration{ordinary, ns}, true},
		{"ordinary function", "custom_tool_call", "", []declaration{ordinary}, false},
	} {
		call := emittedCall{"exec", tc.kind, tc.namespace}
		if err := call.checkKind(tc.tools); (err == nil) != tc.valid {
			t.Errorf("%s: valid=%t, err=%v", tc.name, tc.valid, err)
		}
	}
}
