package computeruse

import (
	"fmt"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// Gemini's predefined actions use flat function names and coordinates
// normalized to 0..999, independent of the screenshot resolution.
func Gemini(environment string, exclude []string) ([]provider.Tool, error) {
	xy := integer(0, 999)
	key := schema{"key": text()}
	m := []provider.Tool{
		member("click", "Tap or left-click a position.", schema{"x": xy, "y": xy}, "x", "y"),
		member("type", "Type literal text.", schema{"text": text(), "press_enter": schema{"type": "boolean"}}, "text"),
		member("drag_and_drop", "Drag from start to end.", schema{"start_x": xy, "start_y": xy, "end_x": xy, "end_y": xy}, "start_x", "start_y", "end_x", "end_y"),
		member("wait", "Wait for the screen to update.", schema{"seconds": schema{"type": "integer", "minimum": 0}}),
		member("press_key", "Press and release a key.", key, "key"),
		member("take_screenshot", "Capture the current screen.", nil),
	}
	switch environment {
	case "ENVIRONMENT_BROWSER", "ENVIRONMENT_UNSPECIFIED":
		m = append(m, member("go_forward", "Move forward in browser history.", nil), member("navigate", "Open a URL.", schema{"url": text()}, "url"))
	case "ENVIRONMENT_MOBILE":
		m = append(m, member("open_app", "Open an app by name.", schema{"app_name": text()}, "app_name"), member("list_apps", "List available apps.", nil),
			member("long_press", "Long press at a position.", schema{"x": xy, "y": xy, "seconds": schema{"type": "integer", "minimum": 0}}, "x", "y"))
	case "ENVIRONMENT_DESKTOP":
	default:
		return nil, fmt.Errorf("unknown computerUse environment %q", environment)
	}
	if environment != "ENVIRONMENT_DESKTOP" {
		m = append(m, member("go_back", "Go back one page or screen.", nil))
	}
	if environment != "ENVIRONMENT_MOBILE" {
		for _, name := range []string{"double_click", "triple_click", "middle_click", "right_click", "mouse_down", "mouse_up", "move"} {
			m = append(m, member(name, "Perform the pointer action at the given position.", schema{"x": xy, "y": xy}, "x", "y"))
		}
		m = append(m, member("key_down", "Hold a key.", key, "key"), member("key_up", "Release a key.", key, "key"),
			member("hotkey", "Press a key combination.", schema{"keys": stringsList()}, "keys"),
			member("scroll", "Scroll at the specified position.", schema{"x": xy, "y": xy, "direction": enum("up", "down", "left", "right"), "magnitude_in_pixels": xy}, "x", "y", "direction"))
	}
	for _, name := range exclude {
		if !slices.ContainsFunc(m, func(t provider.Tool) bool { return t.Name == name }) {
			return nil, fmt.Errorf("unknown excluded computerUse function %q", name)
		}
	}
	m = slices.DeleteFunc(m, func(t provider.Tool) bool { return slices.Contains(exclude, t.Name) })
	for i := range m {
		t := &m[i]
		t.Dialect = DialectGemini
		t.Description += " Use normalized coordinates from 0 to 999."
		t.Parameters["properties"].(schema)["intent"] = schema{"type": "string", "description": "Explain the intended action."}
		required, _ := t.Parameters["required"].([]string)
		t.Parameters["required"] = append(required, "intent")
	}
	return m, nil
}
