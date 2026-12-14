package computeruse

import (
	"reflect"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestParseCall_OpenAI(t *testing.T) {
	call := ParseCall(`{"call_id":"call_1","actions":[{"type":"click","button":"left","x":10,"y":20}],"pending_safety_checks":[{"id":"sc_1","code":"malicious_instructions","message":"check this"}]}`)

	if call.CallID != "call_1" || len(call.Actions) != 1 {
		t.Fatalf("call: %+v", call)
	}
	if call.Actions[0]["type"] != "click" {
		t.Fatalf("action: %+v", call.Actions[0])
	}
	if len(call.PendingSafetyChecks) != 1 || call.PendingSafetyChecks[0].ID != "sc_1" {
		t.Fatalf("safety checks: %+v", call.PendingSafetyChecks)
	}
}

func TestCallArgsStableAcrossReplay(t *testing.T) {
	call := ParseCall(`{"call_id":"call_1","actions":[{"type":"click","button":"left","x":10,"y":20}]}`)
	want := call.Args()
	for range 100 {
		if got := ParseCall(want).Args(); got != want {
			t.Fatalf("replayed arguments changed the cached prompt: got %s, want %s", got, want)
		}
	}
}

func TestFunctionTool(t *testing.T) {
	display := &provider.Display{Width: 1280, Height: 800}

	openai := FunctionTool(provider.Tool{Kind: provider.ToolKindComputer, Name: Name, Dialect: DialectOpenAI, Display: display})
	if openai.Kind != provider.ToolKindFunction || openai.Name != Name || openai.Parameters == nil {
		t.Fatalf("openai tool: %+v", openai)
	}

	anthropic := FunctionTool(provider.Tool{Kind: provider.ToolKindComputer, Name: Name, Dialect: DialectAnthropic, Display: display})
	if anthropic.Kind != provider.ToolKindFunction || anthropic.Name != Name || anthropic.Parameters == nil {
		t.Fatalf("anthropic tool: %+v", anthropic)
	}

	if reflect.DeepEqual(openai.Parameters, anthropic.Parameters) {
		t.Fatal("dialect schemas should differ")
	}
}

// schemaEnum pulls the enum of a top-level string property out of an emulated
// tool schema.
func schemaEnum(t *testing.T, params map[string]any, property string) []string {
	t.Helper()

	props, _ := params["properties"].(map[string]any)
	field, _ := props[property].(map[string]any)
	values, _ := field["enum"].([]string)

	if len(values) == 0 {
		t.Fatalf("no enum on property %q", property)
	}

	return values
}

func requireCovers(t *testing.T, got []string, want []string, label string) {
	t.Helper()

	have := map[string]bool{}
	for _, v := range got {
		have[v] = true
	}

	var missing []string
	for _, v := range want {
		if !have[v] {
			missing = append(missing, v)
		}
	}

	if len(missing) > 0 {
		t.Errorf("%s is missing %v (have %v)", label, missing, got)
	}

	allowed := map[string]bool{}
	for _, v := range want {
		allowed[v] = true
	}

	var extra []string
	for _, v := range got {
		if !allowed[v] {
			extra = append(extra, v)
		}
	}

	if len(extra) > 0 {
		t.Errorf("%s advertises %v, which the native tool does not accept", label, extra)
	}
}

// The emulation keeps the client's dialect, so its schema has to advertise the
// same actions the native Anthropic computer toolset accepts — a narrower enum
// silently removes capability the client believes it registered.
// Source: computer_toolset_20260801 (docs, 2026-08-19).
func TestFunctionToolAnthropicCoversNativeActions(t *testing.T) {
	tool := FunctionTool(provider.Tool{Kind: provider.ToolKindComputer, Name: Name, Dialect: DialectAnthropic})

	requireCovers(t, schemaEnum(t, tool.Parameters, "action"), []string{
		"screenshot", "zoom", "left_click", "right_click", "middle_click",
		"double_click", "triple_click", "left_click_drag", "mouse_move",
		"left_mouse_down", "left_mouse_up", "cursor_position", "scroll",
		"type", "key", "hold_key", "wait",
	}, "anthropic action enum")

	props, _ := tool.Parameters["properties"].(map[string]any)

	for _, param := range []string{"coordinate", "start_coordinate", "text", "region", "repeat", "scroll_direction", "scroll_amount", "duration"} {
		if _, ok := props[param]; !ok {
			t.Errorf("anthropic schema is missing the %q parameter", param)
		}
	}
}

// Source: ResponseComputerToolCallAction union, openai-go v3.
func TestFunctionToolOpenAICoversNativeActions(t *testing.T) {
	tool := FunctionTool(provider.Tool{Kind: provider.ToolKindComputer, Name: Name, Dialect: DialectOpenAI})

	props, _ := tool.Parameters["properties"].(map[string]any)
	actions, _ := props["actions"].(map[string]any)
	items, _ := actions["items"].(map[string]any)

	requireCovers(t, schemaEnum(t, items, "type"), []string{
		"screenshot", "click", "double_click", "move", "drag",
		"keypress", "type", "scroll", "wait",
	}, "openai action enum")

	requireCovers(t, schemaEnum(t, items, "button"), []string{
		"left", "right", "wheel", "back", "forward",
	}, "openai button enum")
}
