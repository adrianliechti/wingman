package anthropic

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider/tools/computeruse"
	"github.com/stretchr/testify/require"
)

func memberWire(backend, group, name, args string) string {
	alias := "wingman_" + group
	if backend != "openai" {
		return functionStream(backend, alias+"_"+name, "use_1", args)
	}
	return strings.Replace(functionStream(backend, name, "use_1", args), `"name":"`+name+`"`, `"name":"`+name+`","namespace":"`+alias+`"`, 1)
}
func TestToolsetAcrossProviders(t *testing.T) {
	for _, backend := range []string{"openai", "claude", "gemini"} {
		for _, stream := range []bool{false, true} {
			for _, group := range []string{"browser", "computer"} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", backend, group, stream), func(t *testing.T) {
					args := `{"coordinate":[21,42]}`
					if group == "browser" {
						args = `{"target":{"type":"ref","ref":"ref_7"},"tab_id":"tab7"}`
					}
					client := searchClient(t, func(body map[string]any) {
						data, _ := json.Marshal(body["tools"])
						for _, name := range []string{"wingman_computer", "wingman_browser"} {
							require.Contains(t, string(data), name)
						}
						require.NotContains(t, string(data), "javascript_exec")
					}, memberWire(backend, group, "left_click", args))
					router := featureRouter(clientFunctionBackend(t, backend, client))
					body := map[string]any{"model": "target", "max_tokens": 500, "stream": stream, "messages": []any{map[string]string{"role": "user", "content": "select"}}, "tools": []any{map[string]string{"type": computeruse.BrowserToolset}, map[string]string{"type": computeruse.ComputerToolset}}}
					rec := featurePost(t, router, "/messages", body)
					if stream {
						require.Equal(t, 1, strings.Count(rec.Body.String(), "input_json_delta"), rec.Body.String())
					}
					blocks := progressOutput(t, rec, "messages", stream)
					require.Len(t, blocks, 1)
					b := blocks[0].(map[string]any)
					require.Equal(t, "left_click", b["name"])
					require.Equal(t, group, b["toolset_name"])
					require.Equal(t, "use_1", b["id"])
					actual, err := json.Marshal(b["input"])
					require.NoError(t, err)
					require.JSONEq(t, args, string(actual))
				})
			}
		}
	}
}

func TestToolsetDeferredBrowserState(t *testing.T) {
	group, err := computeruse.Toolset(computeruse.BrowserToolset, nil)
	require.NoError(t, err)
	configs := map[string]any{}
	for _, m := range group.Tools {
		configs[m.Name] = map[string]bool{"defer_loading": true}
	}
	var requests []string
	client := searchClient(t, func(body map[string]any) { data, _ := json.Marshal(body); requests = append(requests, string(data)) },
		functionStream("gemini", "search_tools", "find_1", `{"pattern":"list_tabs"}`), memberWire("gemini", "browser", "list_tabs", `{}`), geminiFeatureStream)
	router := featureRouter(clientFunctionBackend(t, "gemini", client))
	user := map[string]string{"role": "user", "content": "list tabs"}
	body := map[string]any{"model": "target", "max_tokens": 500, "messages": []any{user}, "tools": []any{
		map[string]any{"type": computeruse.BrowserToolset, "configs": configs}, map[string]string{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"}}}
	blocks := progressOutput(t, featurePost(t, router, "/messages", body), "messages", false)
	require.Len(t, requests, 2)
	require.NotContains(t, requests[0], "wingman_browser")
	require.Contains(t, requests[1], "wingman_browser_list_tabs")
	require.Contains(t, requests[1], "wingman_browser_left_click")
	require.Equal(t, "browser", blocks[len(blocks)-1].(map[string]any)["toolset_name"])
	state := map[string]any{"type": "browser_state", "tabs": []any{map[string]any{"tab_id": "tab-1", "active": true, "title": "Orchid", "url": sourceURL}}}
	result := map[string]any{"type": "tool_result", "toolset_name": "computer", "tool_use_id": "use_1", "content": []any{state}}
	body["messages"] = []any{user, map[string]any{"role": "assistant", "content": blocks}, map[string]any{"role": "user", "content": []any{result}}}
	require.Equal(t, 400, featurePost(t, router, "/messages", body).Code)
	result["toolset_name"] = "browser"
	rec := featurePost(t, router, "/messages", body)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Len(t, requests, 3)
	require.Contains(t, requests[2], "tab-1")
	require.Equal(t, 2, strings.Count(requests[2], "skip_thought_signature_validator"))
}
func TestToolsetInvalidDeclaration(t *testing.T) {
	for _, bad := range []string{
		`[{"type":"browser_toolset_20260801","name":"browser"}]`,
		`[{"type":"computer_toolset_20260801","display_width_px":0}]`,
		`[{"type":"browser_toolset_20260801","defer_loading":false}]`,
		`[{"type":"browser_toolset_20260801","configs":{"unknown":{"enabled":true}}}]`,
		`[{"type":"browser_toolset_20260801"},{"name":"wingman_browser_screenshot","input_schema":{"type":"object"}}]`,
		`[{"type":"computer_toolset_20260801"},{"type":"computer_20251124","name":"computer"}]`,
	} {
		var tools []ToolParam
		require.NoError(t, json.Unmarshal([]byte(bad), &tools))
		_, err := toTools(tools)
		require.Error(t, err, bad)
	}
}
func TestComputerPreviewAcrossProviders(t *testing.T) {
	for _, backend := range []string{"openai", "claude", "gemini"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", backend, stream), func(t *testing.T) {
				_, _, body := clientToolRequest("responses")
				body["tools"] = []any{map[string]any{"type": "computer_use_preview", "display_width": 1280, "display_height": 800, "environment": "browser"}}
				body["stream"] = stream
				client := searchClient(t, func(map[string]any) {}, functionStream(backend, "computer", "one", `{"actions":[{"type":"screenshot"}]}`), functionStream(backend, "computer", "two", `{"actions":[{"type":"screenshot"},{"type":"wait"}]}`))
				router := featureRouter(clientFunctionBackend(t, backend, client))
				blocks := progressOutput(t, featurePost(t, router, "/responses", body), "responses", stream)
				b := blocks[0].(map[string]any)
				require.Nil(t, b["actions"])
				require.Equal(t, "screenshot", b["action"].(map[string]any)["type"])
				rec := featurePost(t, router, "/responses", body)
				require.NotContains(t, rec.Body.String(), "response.output_item.done")
				require.Contains(t, rec.Body.String(), "exactly one action")
			})
		}
	}
}

func TestComputerZoomByVersion(t *testing.T) {
	for _, tc := range []struct {
		version string
		zoom    bool
	}{{"computer_20250124", false}, {"computer_20251124", false}, {"computer_20251124", true}} {
		tools, err := toTools([]ToolParam{{Type: tc.version, Name: "computer", EnableZoom: tc.zoom}})
		require.NoError(t, err)
		data, _ := json.Marshal(computeruse.FunctionTool(tools[0]).Parameters)
		require.Equal(t, tc.zoom, strings.Contains(string(data), `"zoom"`))
		err = computeruse.ValidateTool(tools[0], `{"action":"zoom","region":[0,0,4,4]}`)
		require.Equal(t, tc.zoom, err == nil)
	}
}
