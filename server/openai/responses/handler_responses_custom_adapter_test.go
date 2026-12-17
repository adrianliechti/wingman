package responses

import (
	"encoding/json/v2"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
	"github.com/stretchr/testify/require"
)

// Simulate a Responses backend that only supplies the terminal snapshot.
// The client must still get a complete stream with the original tool type.
func functionResponse(t *testing.T, id, name, namespace, args string) string {
	t.Helper()
	call := FunctionCallOutputItem{ID: "fc_" + id, Type: "function_call", Name: name, Namespace: namespace, CallID: id, Arguments: args, Status: "completed"}
	data, err := json.Marshal(call)
	require.NoError(t, err)
	return "data: " + `{"type":"response.completed","response":{"status":"completed","output":[` + string(data) + `]}}` + "\n\n"
}

func TestResponsesCustomToolIdentity(t *testing.T) {
	const literal = `{"input":"nested — 🐝"}`
	const group = `{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}`
	const ordinary = `{"type":"function","name":"exec","parameters":{"type":"object"}}`
	for _, tc := range []struct {
		name, tools, namespace, wantNS string
		custom                         bool
	}{
		{"implicit", group, "", "functions", true},
		{"explicit", group, "functions", "functions", true},
		{"top level wins", ordinary + "," + group, "", "", false},
		{"explicit wins", group + "," + ordinary, "functions", "functions", true},
		{"other namespace", group + `,{"type":"namespace","name":"other","tools":[` + ordinary + `]}`, "other", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := custom.Wrap(literal)
			upstream, requests := upstreamResponder(t, functionResponse(t, "c", "exec", tc.namespace, wrapped))
			body := `{"model":"test","stream":true,"input":"run","tools":[` + tc.tools + `]}`
			_, wire := reviewRequestBody(t, upstream, true, body)
			final := checkSDKStream(t, wire, "completed")
			require.Len(t, *requests, 1)
			item := final["output"].([]any)[0].(map[string]any)
			require.Equal(t, "c", item["call_id"])
			namespace, _ := item["namespace"].(string)
			require.Equal(t, tc.wantNS, namespace)
			if tc.custom {
				require.Equal(t, "custom_tool_call", item["type"])
				require.Equal(t, literal, item["input"])
				require.Contains(t, wire, "event: response.custom_tool_call_input.done")
				require.NotContains(t, wire, "event: response.function_call_arguments.")
			} else {
				require.Equal(t, "function_call", item["type"])
				require.Equal(t, wrapped, item["arguments"])
			}
		})
	}
}

func TestResponsesRejectMalformedCustomFunction(t *testing.T) {
	for _, args := range []string{`{}`, `{"bad":true}`, `{"input":null}`, `{"input":"code","extra":1}`} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", args, stream), func(t *testing.T) {
				upstream, requests := upstreamResponder(t, functionResponse(t, "c", "exec", "", args))
				cfg := &config.Config{Policy: noop.New()}
				cfg.RegisterCompleter("test", upstream)
				body := fmt.Sprintf(`{"model":"test","stream":%t,"input":"run","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}]}`, stream)
				rec := httptest.NewRecorder()
				New(cfg).handleResponses(rec, httptest.NewRequest("POST", "/responses", strings.NewReader(body)))
				require.Len(t, *requests, 1)
				require.Contains(t, rec.Body.String(), "custom tool requires a single string input")
				if stream {
					require.Contains(t, rec.Body.String(), "event: response.failed")
					require.NotContains(t, rec.Body.String(), "event: response.output_item.done")
				} else {
					require.Equal(t, 502, rec.Code)
				}
			})
		}
	}
}

func TestResponsesSearchThenCustomTool(t *testing.T) {
	const script = "text('hello')\n"
	const group = `{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec","defer_loading":true,"format":{"type":"grammar","syntax":"lark","definition":"start: SOURCE"}}]}`
	for _, client := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("client=%t/stream=%t", client, stream), func(t *testing.T) {
				execution, helper := "server", "search_tools"
				tools := `[{"type":"tool_search"},` + group + `]`
				if client {
					execution, helper = "client", "tool_search"
					tools = `[{"type":"tool_search","execution":"client"}]`
				}
				upstream, requests := upstreamResponder(t,
					functionResponse(t, "s", helper, "", `{"query":"functions.exec","limit":1}`),
					functionResponse(t, "c", "exec", "", custom.Wrap(script)),
					"data: "+`{"type":"response.completed","response":{"status":"completed","output":[]}}`+"\n\n")
				history := `{"role":"user","content":"run"}`
				send := func() []map[string]any {
					body := fmt.Sprintf(`{"model":"test","stream":%t,"tools":%s,"input":[%s]}`, stream, tools, history)
					raw, wire := reviewRequestBody(t, upstream, stream, body)
					if stream {
						checkSDKStream(t, wire, "completed")
					}
					var reply struct {
						Output []map[string]any `json:"output"`
					}
					require.NoError(t, json.Unmarshal(raw, &reply))
					for _, item := range reply.Output {
						encoded, err := json.Marshal(item)
						require.NoError(t, err)
						history += "," + string(encoded)
					}
					return reply.Output
				}
				items := send()
				require.NotEmpty(t, items)
				require.Equal(t, "tool_search_call", items[0]["type"])
				require.Equal(t, execution, items[0]["execution"])
				require.Len(t, (*requests)[0]["tools"], 1)
				if client {
					require.Len(t, *requests, 1)
					require.Len(t, items, 1)
					history += `,{"type":"tool_search_output","execution":"client","call_id":"s","status":"completed","tools":[` + group + `]}`
					items = send()
				} else {
					require.Len(t, items, 3)
					require.Equal(t, "tool_search_output", items[1]["type"])
					items = items[2:]
				}
				require.Len(t, *requests, 2)
				require.Len(t, items, 1)
				require.Equal(t, "custom_tool_call", items[0]["type"])
				require.Equal(t, "functions", items[0]["namespace"])
				require.Equal(t, script, items[0]["input"])
				require.Equal(t, "c", items[0]["call_id"])
				history += `,{"type":"custom_tool_call_output","call_id":"c","output":"hello"}`
				require.Empty(t, send())
				require.Len(t, *requests, 3)
				for _, r := range (*requests)[1:] {
					var loaded bool
					for _, raw := range r["tools"].([]any) {
						ns := raw.(map[string]any)
						if ns["name"] == "functions" {
							child := ns["tools"].([]any)[0].(map[string]any)
							loaded = child["name"] == "exec" && child["type"] == "function" && child["strict"] == true && child["defer_loading"] == nil
						}
					}
					require.True(t, loaded)
				}
				replayed := (*requests)[2]["input"].([]any)
				require.Len(t, replayed, 5)
				call := replayed[3].(map[string]any)
				require.Equal(t, "function_call", call["type"])
				require.Equal(t, custom.Wrap(script), call["arguments"])
				require.Equal(t, "functions", call["namespace"])
				require.Equal(t, "hello", replayed[4].(map[string]any)["output"])
			})
		}
	}
}
