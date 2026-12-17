// Package computeruse defines ordinary functions in the client's computer
// action format. The client approves and performs every action.
package computeruse

import (
	"encoding/json/v2"
	"fmt"
	"slices"

	"github.com/adrianliechti/wingman/pkg/jsonutil"
	"github.com/adrianliechti/wingman/pkg/provider"
)

const Name = "computer"

const (
	DialectOpenAI        = "openai"
	DialectOpenAIPreview = "openai_preview"
	DialectAnthropic     = "anthropic"
)

// SafetyCheck is a pending or acknowledged safety check of the OpenAI
// computer tool. Preserve these when replaying history on any backend.
type SafetyCheck struct {
	ID      string `json:"id,omitzero"`
	Code    string `json:"code,omitzero"`
	Message string `json:"message,omitzero"`
}

// Call is the canonical computer tool call payload.
type Call struct {
	CallID  string           `json:"call_id,omitzero"`
	Actions []map[string]any `json:"actions,omitempty"`

	PendingSafetyChecks []SafetyCheck `json:"pending_safety_checks,omitempty"`
}

// ParseCall retains every action and pending check in a Responses call.
// Messages uses its own single-action input directly.
func ParseCall(args string) Call {
	var call Call
	if err := jsonutil.Unmarshal([]byte(args), &call); err != nil {
		return Call{}
	}
	return call
}

func (c Call) Args() string {
	data, _ := json.Marshal(c, json.Deterministic(true))
	return string(data)
}

func FunctionTool(t provider.Tool) provider.Tool {
	display := ""
	if t.Display != nil && t.Display.Width > 0 && t.Display.Height > 0 {
		display = fmt.Sprintf(" The screen size is %dx%d pixels.", t.Display.Width, t.Display.Height)
	}

	if t.Display != nil && t.Display.Environment != "" {
		display += fmt.Sprintf(" The environment is %q.", t.Display.Environment)
	}
	fn := provider.Tool{Name: Name, Strict: new(false), InputScoped: t.InputScoped, Deferred: t.Deferred}
	if t.Dialect == DialectAnthropic {
		fn.Description, fn.Parameters = anthropicDescription+display, anthropicSchema()
		if t.Display != nil && !t.Display.EnableZoom {
			props := fn.Parameters["properties"].(schema)
			delete(props, "region")
			action := props["action"].(schema)
			action["enum"] = slices.DeleteFunc(action["enum"].([]string), func(name string) bool { return name == "zoom" })
		}
	} else {
		fn.Description, fn.Parameters = openaiDescription+display, openaiSchema()
		if t.Dialect == DialectOpenAIPreview {
			fn.Description += " Send exactly one action per call."
			fn.Parameters["properties"].(schema)["actions"].(schema)["maxItems"] = 1
		}
	}
	return fn
}

const anthropicDescription = `Control a computer by taking screenshots and performing mouse and keyboard actions, one action per call. ` +
	`Take a screenshot first to see the current state, act, then take another screenshot to verify the result.`

func anthropicSchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{
					"screenshot", "zoom", "left_click", "right_click", "middle_click",
					"double_click", "triple_click", "left_click_drag", "mouse_move",
					"left_mouse_down", "left_mouse_up", "cursor_position", "scroll",
					"type", "key", "hold_key", "wait",
				},
				"description": "The action to perform.",
			},
			"coordinate": map[string]any{
				"type": "array", "minItems": 2, "maxItems": 2,
				"items":       map[string]any{"type": "integer"},
				"description": "[x, y] pixel coordinate for mouse actions (drag target, scroll position). Clicks and scrolls without one act at the cursor.",
			},
			"start_coordinate": map[string]any{
				"type": "array", "minItems": 2, "maxItems": 2,
				"items":       map[string]any{"type": "integer"},
				"description": "[x, y] starting coordinate for left_click_drag.",
			},
			"text": map[string]any{
				"type": "string",
				"description": "Text to type for type; the key or combination to press for key and hold_key " +
					"(e.g. \"ctrl+s\", \"Return\"); or the modifier keys to hold during a click or scroll " +
					"(\"shift\", \"ctrl\", \"alt\", \"super\", joined with \"+\").",
			},
			"region": map[string]any{
				"type": "array", "minItems": 4, "maxItems": 4,
				"items":       map[string]any{"type": "integer"},
				"description": "[x0, y0, x1, y1] region to capture at full resolution for zoom.",
			},
			"repeat": map[string]any{
				"type":        "integer",
				"description": "How many times to repeat the key press (1-100).",
			},
			"scroll_direction": map[string]any{
				"type": "string",
				"enum": []string{"up", "down", "left", "right"},
			},
			"scroll_amount": map[string]any{
				"type":        "integer",
				"description": "Number of wheel clicks to scroll.",
			},
			"duration": map[string]any{
				"type": "number", "minimum": 0, "maximum": 300,
				"description": "Seconds to hold for hold_key, or to pause for wait (up to 300).",
			},
		},
		"required": []string{"action"},
	}
}

const openaiDescription = `Control a computer by taking screenshots and performing mouse and keyboard actions. ` +
	`Take a screenshot first to see the current state, act, then take another screenshot to verify the result.`

func openaiSchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"actions": map[string]any{
				"type": "array", "minItems": 1,
				"description": "Actions to perform, in order.",
				"items": map[string]any{
					"type": "object", "additionalProperties": false,
					"properties": map[string]any{
						"type": map[string]any{
							"type": "string",
							"enum": []string{
								"screenshot", "click", "double_click", "move", "drag",
								"keypress", "type", "scroll", "wait",
							},
						},
						"x": map[string]any{"type": "integer"},
						"y": map[string]any{"type": "integer"},
						"button": map[string]any{
							"type": "string",
							"enum": []string{"left", "right", "wheel", "back", "forward"},
						},
						"keys": map[string]any{
							"type":        "array",
							"items":       map[string]any{"type": "string"},
							"description": "Keys to press together for keypress (e.g. [\"CTRL\", \"S\"]), or modifier keys to hold during a pointer action.",
						},
						"text": map[string]any{
							"type":        "string",
							"description": "Text to type.",
						},
						"path": map[string]any{
							"type": "array", "minItems": 1,
							"items": map[string]any{
								"type": "object", "additionalProperties": false,
								"properties": map[string]any{
									"x": map[string]any{"type": "integer"},
									"y": map[string]any{"type": "integer"},
								}, "required": []string{"x", "y"},
							},
							"description": "Points to traverse for drag.",
						},
						"scroll_x": map[string]any{"type": "integer"},
						"scroll_y": map[string]any{"type": "integer"},
					},
					"required": []string{"type"},
				},
			},
		},
		"required": []string{"actions"},
	}
}
