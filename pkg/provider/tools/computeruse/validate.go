package computeruse

import (
	"encoding/json/v2"
	"sync"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/google/jsonschema-go/jsonschema"
)

func Validate(dialect, args string) error {
	return ValidateTool(provider.Tool{Dialect: dialect}, args)
}

// Validate with the original schema even if the target strips constraints.
// Only check completed calls. A partial batch must never be dispatched.
func ValidateTool(t provider.Tool, args string) error {
	dialect := t.Dialect
	resolve := batchSchema
	if dialect == DialectAnthropic {
		resolve = singleSchema
	}
	schema, err := resolve()
	if err != nil {
		return err
	}
	var input map[string]any
	if json.Unmarshal([]byte(args), &input) != nil || schema.Validate(input) != nil {
		return provider.InvalidResponse("invalid computer action arguments")
	}
	if dialect == DialectAnthropic {
		if t.Display != nil && !t.Display.EnableZoom && input["action"] == "zoom" {
			return provider.InvalidResponse("computer zoom is disabled")
		}
		return requireFields(input, input["action"].(string), singleFields)
	}
	actions := input["actions"].([]any)
	if dialect == DialectOpenAIPreview && len(actions) != 1 {
		return provider.InvalidResponse("computer_use_preview requires exactly one action")
	}
	for _, raw := range actions {
		action := raw.(map[string]any)
		if err := requireFields(action, action["type"].(string), batchFields); err != nil {
			return err
		}
	}
	return nil
}

var singleSchema = resolve(anthropicSchema)
var batchSchema = resolve(openaiSchema)

func resolve(definition func() map[string]any) func() (*jsonschema.Resolved, error) {
	return sync.OnceValues(func() (*jsonschema.Resolved, error) {
		return compile(definition())
	})
}

func compile(definition map[string]any) (*jsonschema.Resolved, error) {
	data, err := json.Marshal(definition)
	if err != nil {
		return nil, err
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, err
	}
	return schema.Resolve(nil)
}

// Function schemas describe the union. Which fields are required depends on
// the selected action. Missing coordinates cannot be assumed to mean (0,0),
// but Anthropic clicks and scrolls without one act at the cursor.
var batchFields = map[string][]string{
	"click": {"x", "y", "button"}, "double_click": {"x", "y"}, "move": {"x", "y"},
	"drag": {"path"}, "keypress": {"keys"}, "type": {"text"},
	"scroll": {"x", "y", "scroll_x", "scroll_y"},
}

var singleFields = map[string][]string{
	"mouse_move": {"coordinate"}, "left_click_drag": {"start_coordinate", "coordinate"}, "zoom": {"region"},
	"scroll": {"scroll_direction", "scroll_amount"},
	"key":    {"text"}, "type": {"text"}, "hold_key": {"text", "duration"}, "wait": {"duration"},
}

// An empty list counts as missing: a keypress needs a key and a drag a path.
func requireFields(input map[string]any, action string, fields map[string][]string) error {
	for _, key := range fields[action] {
		if list, ok := input[key].([]any); input[key] == nil || ok && len(list) == 0 {
			return provider.InvalidResponse("computer %s requires %s", action, key)
		}
	}
	return nil
}
