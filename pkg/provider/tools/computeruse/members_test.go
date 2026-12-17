package computeruse

import (
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/stretchr/testify/require"
)

func memberCatalog(t *testing.T, tools []provider.Tool, names string) map[string]provider.Tool {
	t.Helper()
	result := map[string]provider.Tool{}
	var got []string
	for _, m := range tools {
		_, err := compile(m.Parameters)
		require.NoError(t, err, m.Name)
		got = append(got, m.Name)
		result[m.Name] = m
	}
	require.ElementsMatch(t, strings.Fields(names), got)
	return result
}

func TestToolsetCatalog(t *testing.T) {
	desktop, err := Toolset(ComputerToolset, nil)
	require.NoError(t, err)
	clicks := "left_click right_click middle_click double_click triple_click"
	d := memberCatalog(t, desktop.Tools, clicks+" screenshot zoom left_click_drag mouse_move left_mouse_down left_mouse_up cursor_position scroll type key hold_key wait")
	require.NoError(t, ValidateMember(d["left_click"], "{}"))
	require.Error(t, ValidateMember(d["zoom"], `{"region":[1,2,3]}`))
	require.Error(t, ValidateMember(d["key"], `{"text":"a","repeat":101}`))
	browser, err := Toolset(BrowserToolset, nil)
	require.NoError(t, err)
	names := clicks + " navigate screenshot zoom hover left_click_drag left_mouse_down left_mouse_up mouse_move scroll scroll_to type key hold_key wait read_page find get_page_text form_input list_tabs new_tab switch_tab close_tab"
	b := memberCatalog(t, browser.Tools, names)
	require.NoError(t, ValidateMember(b["left_click"], `{"target":{"type":"ref","ref":"ref_5"}}`))
	require.NoError(t, ValidateMember(b["left_click"], `{"target":{"type":"coordinate","x":5,"y":99}}`))
	require.Error(t, ValidateMember(b["left_click"], `{"target":{"type":"ref","ref":"r","x":0}}`))
	require.Error(t, ValidateMember(b["wait"], `{"duration":31}`))
	require.Error(t, ValidateMember(b["switch_tab"], `{}`))
	optional := "read_console read_network javascript_exec file_upload"
	cfg := map[string]MemberConfig{}
	for _, m := range strings.Fields(optional) {
		cfg[m] = MemberConfig{Enabled: new(true)}
	}
	all, err := Toolset(BrowserToolset, cfg)
	require.NoError(t, err)
	upload := memberCatalog(t, all.Tools, names+" "+optional)["file_upload"]
	require.Error(t, ValidateMember(upload, `{"target":{"type":"ref","ref":"a"}}`))
	require.NoError(t, ValidateMember(upload, `{"target":{"type":"ref","ref":"a"},"paths":["x"],"document_ids":["doc_1"]}`))
	cfg["file_upload"] = MemberConfig{Enabled: new(true), DeferLoading: true}
	_, err = Toolset(BrowserToolset, cfg)
	require.Error(t, err)
}
func TestGeminiComputerCatalog(t *testing.T) {
	common := "click type drag_and_drop wait press_key take_screenshot"
	pointer := " double_click triple_click middle_click right_click mouse_down mouse_up move key_down key_up hotkey scroll"
	for env, names := range map[string]string{"BROWSER": common + pointer + " go_back go_forward navigate", "DESKTOP": common + pointer, "MOBILE": common + " go_back long_press open_app list_apps"} {
		members, err := Gemini("ENVIRONMENT_"+env, nil)
		require.NoError(t, err)
		actions := memberCatalog(t, members, names)
		require.NoError(t, ValidateMember(actions["click"], `{"x":0,"y":999,"intent":"select"}`))
		require.Error(t, ValidateMember(actions["click"], `{"x":0,"y":1000,"intent":"select"}`))
		require.Error(t, ValidateMember(actions["click"], `{"x":0,"y":1}`))
	}
	_, err := Gemini("ENVIRONMENT_MOBILE", []string{"navigate"})
	require.Error(t, err)
}
