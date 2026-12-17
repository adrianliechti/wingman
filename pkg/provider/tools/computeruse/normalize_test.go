package computeruse

import "testing"

// Cases follow the Anthropic computer tool reference and the openai-go
// computer action types.
func TestNormalizeThenValidate(t *testing.T) {
	for _, tc := range []struct {
		dialect, args, want string
		valid               bool
	}{
		{DialectAnthropic, `{"action":"left_click"}`, `{"action":"left_click"}`, true},
		{DialectAnthropic, `{"action":"double_click","text":"shift"}`, `{"action":"double_click","text":"shift"}`, true},
		{DialectAnthropic, `{"action":"scroll","scroll_direction":"down","scroll_amount":3}`, `{"action":"scroll","scroll_direction":"down","scroll_amount":3}`, true},
		{DialectAnthropic, `{"action":"key","key":"Return"}`, `{"action":"key","text":"Return"}`, true},
		{DialectAnthropic, `{"action":"key","text":"Return","repeat":null}`, `{"action":"key","text":"Return"}`, true},
		{DialectAnthropic, `{"action":"wait","duration":0.50}`, `{"action":"wait","duration":0.50}`, true},
		{DialectAnthropic, `{"action":"left_click","text":null,"note":"x"}`, `{"action":"left_click","text":null,"note":"x"}`, false},
		{DialectAnthropic, `{"action":"scroll","coordinate":[1,2]}`, `{"action":"scroll","coordinate":[1,2]}`, false},
		{DialectAnthropic, `{"action":"mouse_move"}`, `{"action":"mouse_move"}`, false},
		{DialectAnthropic, `{"action":"key","keys":["Return"]}`, `{"action":"key","keys":["Return"]}`, false},
		{DialectOpenAI, `{"actions":[{"type":"click","x":1,"y":2}]}`, `{"actions":[{"type":"click","button":"left","x":1,"y":2}]}`, true},
		{DialectOpenAI, `{"actions":[{"type":"move","x":1,"y":2,"keys":null}]}`, `{"actions":[{"type":"move","x":1,"y":2}]}`, true},
		{DialectOpenAI, `{"actions":[{"type":"double_click","x":1,"y":2}]}`, `{"actions":[{"type":"double_click","x":1,"y":2,"keys":[]}]}`, true},
		{DialectOpenAI, `{"actions":[{"type":"scroll","x":1,"y":2,"scroll_x":5}]}`, `{"actions":[{"type":"scroll","x":1,"y":2,"scroll_x":5,"scroll_y":0}]}`, true},
		{DialectOpenAI, `{"actions":[{"type":"click"}]}`, `{"actions":[{"type":"click","button":"left"}]}`, false},
		{DialectOpenAI, `{"actions":[{"type":"scroll","x":1,"y":2}]}`, `{"actions":[{"type":"scroll","x":1,"y":2}]}`, false},
		{DialectOpenAI, `{"actions":[{"type":"keypress","keys":[]}]}`, `{"actions":[{"type":"keypress","keys":[]}]}`, false},
	} {
		got := Normalize(tc.dialect, tc.args)
		if got != tc.want {
			t.Errorf("Normalize(%s) = %s, want %s", tc.args, got, tc.want)
			continue
		}
		if err := Validate(tc.dialect, got); (err == nil) != tc.valid {
			t.Errorf("Validate(%s) = %v, want valid %t", got, err, tc.valid)
		}
	}
	if got := Normalize(DialectOpenAI, `{"actions":[1]}`); got != `{"actions":[1]}` {
		t.Errorf("changed a malformed batch: %s", got)
	}
}
