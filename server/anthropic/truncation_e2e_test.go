package anthropic

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
	"github.com/adrianliechti/wingman/test/harness"
	"github.com/stretchr/testify/require"
)

// incompleteStream ends a Responses upstream at max_output_tokens. Each item
// is a function call given as name and arguments; the last one is cut off.
func incompleteStream(calls ...[2]string) string {
	var items []string
	for i, call := range calls {
		status := "completed"
		if i == len(calls)-1 {
			status = "incomplete"
		}
		items = append(items, fmt.Sprintf(`{"type":"function_call","id":"fc_%d","call_id":"call_%d","name":%q,"arguments":%q,"status":%q}`, i, i, call[0], call[1], status))
	}
	return `data: {"type":"response.incomplete","response":{"id":"resp_1","model":"gpt-6-astra","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + strings.Join(items, ",") + `],"usage":{"input_tokens":20,"output_tokens":30}}}` + "\n\n"
}

// https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons
// A tool_use cut off by max_tokens is returned with stop_reason max_tokens.
func TestTruncatedClientCallKeepsStopReason(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			client := featureClient(t, incompleteStream([2]string{"bash", `{"command":"ls -`}), func(*http.Request, map[string]any) {})
			rec := featurePost(t, featureRouter(clientFunctionBackend(t, "openai", client)), "/messages", map[string]any{
				"model": "target", "stream": stream, "max_tokens": 16,
				"messages": []any{map[string]any{"role": "user", "content": "List files."}},
				"tools":    []any{map[string]any{"type": "bash_20250124", "name": "bash"}},
			})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), `"stop_reason":"max_tokens"`)
			if !stream {
				blocks := progressOutput(t, rec, "messages", stream)
				require.Equal(t, []any{map[string]any{"type": "tool_use", "id": "call_0", "name": "bash", "input": map[string]any{}, "caller": map[string]any{"type": "direct"}}}, blocks)
				return
			}
			events, err := harness.ParseSSE(rec.Body)
			require.NoError(t, err)
			var types []string
			for _, event := range events {
				types = append(types, event.Event)
			}
			require.Equal(t, []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}, types)
			require.Equal(t, `{"command":"ls -`, events[2].Data["delta"].(map[string]any)["partial_json"])
		})
	}
}

// Calls explicitly completed before the cutoff must still be valid.
func TestTruncatedResponseChecksFinishedCalls(t *testing.T) {
	_, _, body := clientToolRequest("responses")
	body["tools"] = append(body["tools"].([]any), map[string]any{"type": "custom", "name": "code"})
	for _, stream := range []bool{false, true} {
		body["stream"] = stream
		cut := [2]string{"computer", `{"actions":[{"type":"scr`}
		for _, tc := range []struct {
			name, args string
			valid      bool
		}{
			{"computer", `{"actions":[{"type":"screenshot"}]}`, true},
			{"computer", `{"actions":[{"type":"teleport"}]}`, false},
			{"code", `{"input":"unfinished`, false},
		} {
			client := featureClient(t, incompleteStream([2]string{tc.name, tc.args}, cut), func(*http.Request, map[string]any) {})
			rec := featurePost(t, featureRouter(clientFunctionBackend(t, "openai", client)), "/responses", body)
			if !tc.valid {
				if stream {
					require.Contains(t, rec.Body.String(), "response.failed")
				} else {
					require.Equal(t, http.StatusBadGateway, rec.Code)
				}
				require.NotContains(t, rec.Body.String(), "response.output_item.done")
				continue
			}
			items := progressOutput(t, rec, "responses", stream)
			require.Len(t, items, 2)
			require.Equal(t, "completed", items[0].(map[string]any)["status"])
			require.Equal(t, "incomplete", items[1].(map[string]any)["status"])
		}
	}
}

func TestTruncatedResponseUsesItemStatus(t *testing.T) {
	const screenshot = `{"actions":[{"type":"screenshot"}]}`
	mixed := incompleteStream([2]string{"code", custom.Wrap("print(1)")}, [2]string{"computer", screenshot})
	// Some providers report item status only on output_item.done. Others
	// revise that status in the terminal output without sending more deltas.
	const done = `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"call_0","name":"computer","arguments":"{\"actions\":[{\"type\":\"screenshot\"}]}","status":"incomplete"}}` + "\n\n"
	const cutoff = `data: {"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}` + "\n\n"
	const open = `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_0","call_id":"call_0","name":"computer","arguments":"","status":"in_progress"}}` + "\n\n" +
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_0","delta":"{\"actions\":[{\"type\":\"screenshot\"}]}" }` + "\n\n"
	single := incompleteStream([2]string{"computer", screenshot})
	filtered := strings.Replace(single, "max_output_tokens", "content_filter", 1)
	for _, tc := range []struct {
		name, wire, reason string
	}{
		{"completed custom then incomplete computer", mixed, "max_output_tokens"},
		{"item done only", done + cutoff, "max_output_tokens"},
		{"open item", open + cutoff, "max_output_tokens"},
		{"terminal correction", strings.Replace(done, `"status":"incomplete"`, `"status":"completed"`, 1) + single, "max_output_tokens"},
		{"filtered", filtered, "content_filter"},
		{"filtered without item status", strings.Replace(filtered, `,"status":"incomplete"}]`, `}]`, 1), "content_filter"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				_, _, body := clientToolRequest("responses")
				body["tools"] = append(body["tools"].([]any), map[string]any{"type": "custom", "name": "code"})
				body["stream"] = stream
				client := featureClient(t, tc.wire, func(*http.Request, map[string]any) {})
				rec := featurePost(t, featureRouter(clientFunctionBackend(t, "openai", client)), "/responses", body)
				wire := rec.Body.String()
				require.Contains(t, wire, `"reason":"`+tc.reason+`"`)
				if stream {
					require.Contains(t, wire, "response.incomplete")
				}
				items := progressOutput(t, rec, "responses", stream)
				if tc.wire == mixed {
					require.Len(t, items, 2)
					first := items[0].(map[string]any)
					require.Equal(t, "custom_tool_call", first["type"])
					require.Equal(t, "print(1)", first["input"])
					require.Equal(t, "completed", first["status"])
					if stream {
						require.Contains(t, wire, "response.custom_tool_call_input.done")
					}
					items = items[1:]
				}
				require.Len(t, items, 1)
				call := items[0].(map[string]any)
				require.Equal(t, "computer_call", call["type"])
				require.Equal(t, "incomplete", call["status"])
			})
		}
	}
}

func TestClaudeCutoffBeforeFirstArgument(t *testing.T) {
	for _, api := range []string{"messages", "responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", api, stream), func(t *testing.T) {
				_, name, body := clientToolRequest(api)
				body["stream"] = stream
				wire := claudeFunctionStream(name)
				wire = wire[:strings.Index(wire, "event: content_block_delta")] + wire[strings.Index(wire, "event: content_block_stop"):]
				wire = strings.Replace(wire, `"stop_reason":"tool_use"`, `"stop_reason":"max_tokens"`, 1)
				client := featureClient(t, wire, func(*http.Request, map[string]any) {})
				rec := featurePost(t, featureRouter(clientFunctionBackend(t, "claude", client)), "/"+api, body)
				payload := rec.Body.String()
				items := progressOutput(t, rec, api, stream)
				require.Len(t, items, 1)
				call := items[0].(map[string]any)
				if api == "messages" {
					require.Contains(t, payload, `"stop_reason":"max_tokens"`)
					require.Equal(t, "tool_use", call["type"])
					require.Equal(t, map[string]any{}, call["input"])
				} else {
					require.Contains(t, payload, `"reason":"max_output_tokens"`)
					require.Equal(t, "computer_call", call["type"])
					require.Equal(t, "incomplete", call["status"])
				}
			})
		}
	}
}

func TestTruncatedToolSearchArguments(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"goal": map[string]any{"type": "string"}}}
	query := incompleteStream([2]string{"search_tools", `{"query":"lookup"}`})
	for _, tc := range []struct {
		name, execution, wire string
		arguments             map[string]any
	}{
		{"client", "client", incompleteStream([2]string{"tool_search", `{"goal":"loo`}), map[string]any{}},
		{"server", "server", incompleteStream([2]string{"search_tools", `{"query":"loo`}), map[string]any{}},
		{"unexecuted query", "server", strings.Replace(query, `"status":"incomplete"}]`, `"status":"completed"}]`, 1), map[string]any{"query": "lookup"}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				client := searchClient(t, func(map[string]any) {}, tc.wire)
				rec := featurePost(t, featureRouter(clientFunctionBackend(t, "openai", client)), "/responses", map[string]any{
					"model": "target", "stream": stream, "input": "Find lookup.",
					"tools": []any{
						map[string]any{"type": "tool_search", "execution": tc.execution, "parameters": schema},
						map[string]any{"type": "function", "name": "lookup", "parameters": schema, "defer_loading": true},
					},
				})
				require.Contains(t, rec.Body.String(), `"reason":"max_output_tokens"`)
				items := progressOutput(t, rec, "responses", stream)
				require.Len(t, items, 1)
				call := items[0].(map[string]any)
				require.Equal(t, "tool_search_call", call["type"])
				require.Equal(t, tc.execution, call["execution"])
				require.Equal(t, "incomplete", call["status"])
				require.Equal(t, tc.arguments, call["arguments"])
			})
		}
	}
}

func TestMalformedCompletedToolSearch(t *testing.T) {
	for _, tc := range []struct {
		execution, wire, failure string
	}{
		{"client", functionStream("openai", "tool_search", "call_1", `{"query":"loo`), "invalid tool search arguments"},
		{"server", functionStream("openai", "search_tools", "call_1", `{"query":"loo`), "invalid tool search arguments"},
		{"server", strings.Replace(searchStream("openai", "responses"), `"status":"completed"}]`, `"status":"incomplete"}]`, 1), "incomplete hosted tool call"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.execution, tc.failure, stream), func(t *testing.T) {
				client := searchClient(t, func(map[string]any) {}, tc.wire)
				rec := featurePost(t, featureRouter(clientFunctionBackend(t, "openai", client)), "/responses", map[string]any{
					"model": "target", "stream": stream, "input": "Find lookup.",
					"tools": []any{
						map[string]any{"type": "tool_search", "execution": tc.execution},
						map[string]any{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}, "defer_loading": true},
					},
				})
				if stream {
					require.Contains(t, rec.Body.String(), "response.failed")
					require.NotContains(t, rec.Body.String(), "response.output_item.done")
				} else {
					require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
				}
				require.Contains(t, rec.Body.String(), tc.failure)
			})
		}
	}
}

// A client tool_search_output can add a custom tool to a namespace the request
// already declares.
func TestSearchedCustomToolInDeclaredNamespace(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			client := featureClient(t, functionStream("claude", "crm_code", "toolu_1", custom.Wrap("print(1)")), func(*http.Request, map[string]any) {})
			rec := featurePost(t, featureRouter(clientFunctionBackend(t, "claude", client)), "/responses", map[string]any{
				"model": "target", "stream": stream,
				"tools": []any{
					map[string]any{"type": "tool_search", "execution": "client", "parameters": schema},
					map[string]any{"type": "namespace", "name": "crm", "description": "Customers", "tools": []any{
						map[string]any{"type": "function", "name": "lookup", "parameters": schema},
					}},
				},
				"input": []any{
					map[string]any{"role": "user", "content": "Run code."},
					map[string]any{"type": "tool_search_call", "call_id": "search_1", "execution": "client", "arguments": map[string]any{"goal": "code"}},
					map[string]any{"type": "tool_search_output", "call_id": "search_1", "execution": "client", "tools": []any{
						map[string]any{"type": "namespace", "name": "crm", "description": "Customers", "tools": []any{
							map[string]any{"type": "custom", "name": "code"},
						}},
					}},
				},
			})
			items := progressOutput(t, rec, "responses", stream)
			require.Len(t, items, 1)
			call := items[0].(map[string]any)
			require.Equal(t, "custom_tool_call", call["type"], call)
			require.Equal(t, "crm", call["namespace"])
			require.Equal(t, "code", call["name"])
			require.Equal(t, "print(1)", call["input"])
		})
	}
}
