package computeruse

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"slices"

	"github.com/adrianliechti/wingman/pkg/jsonutil"
	"github.com/adrianliechti/wingman/pkg/provider"
)

// The documented fields of each format. Null decodes as the zero value and
// marshals as nothing, so null means absent. Numbers keep their exact text.
// GPT names the key of a key action "key" instead of "text".
type singleAction struct {
	Action          string            `json:"action"`
	Coordinate      []jsonutil.Number `json:"coordinate,omitzero"`
	StartCoordinate []jsonutil.Number `json:"start_coordinate,omitzero"`
	Text            *string           `json:"text,omitzero"`
	Key             *string           `json:"key,omitzero"`
	Region          []jsonutil.Number `json:"region,omitzero"`
	Repeat          *jsonutil.Number  `json:"repeat,omitzero"`
	ScrollDirection string            `json:"scroll_direction,omitzero"`
	ScrollAmount    *jsonutil.Number  `json:"scroll_amount,omitzero"`
	Duration        *jsonutil.Number  `json:"duration,omitzero"`
}

type batch struct {
	Actions []batchAction `json:"actions"`
}

type batchAction struct {
	Type    string           `json:"type"`
	Button  string           `json:"button,omitzero"`
	X       *jsonutil.Number `json:"x,omitzero"`
	Y       *jsonutil.Number `json:"y,omitzero"`
	Path    []point          `json:"path,omitzero"`
	ScrollX *jsonutil.Number `json:"scroll_x,omitzero"`
	ScrollY *jsonutil.Number `json:"scroll_y,omitzero"`
	Keys    []string         `json:"keys,omitzero"`
	Text    *string          `json:"text,omitzero"`
}

type point struct {
	X *jsonutil.Number `json:"x,omitzero"`
	Y *jsonutil.Number `json:"y,omitzero"`
}

// Normalize repairs completed arguments only where the intent is plain: null
// is absent, a click without a button is a left click, a double click without
// keys holds none and an omitted scroll axis does not move. Arguments with
// other fields or types are returned unchanged, and validation rejects them
// like any other mistake, such as a pointer action without a position.
func Normalize(dialect, args string) string {
	var action any
	if dialect == DialectAnthropic {
		var single singleAction
		if json.Unmarshal([]byte(args), &single, json.RejectUnknownMembers(true)) != nil || single.Action == "" {
			return args
		}
		if single.Text == nil && (single.Action == "key" || single.Action == "hold_key") {
			single.Text, single.Key = single.Key, nil
		}
		action = single
	} else {
		var calls batch
		if json.Unmarshal([]byte(args), &calls, json.RejectUnknownMembers(true)) != nil || calls.Actions == nil {
			return args
		}
		zero := jsonutil.Number("0")
		for i := range calls.Actions {
			a := &calls.Actions[i]
			switch a.Type {
			case "click":
				a.Button = cmp.Or(a.Button, "left")
			case "double_click":
				if a.Keys == nil {
					a.Keys = []string{}
				}
			case "scroll":
				if a.ScrollX != nil || a.ScrollY != nil {
					a.ScrollX, a.ScrollY = cmp.Or(a.ScrollX, &zero), cmp.Or(a.ScrollY, &zero)
				}
			}
		}
		action = calls
	}
	data, err := json.Marshal(action)
	if err != nil {
		return args
	}
	return string(data)
}

// WithScreen states the size of the latest screenshot on OpenAI computer
// tools, which declare no display. Without it, some models answer in a
// normalized 0-1000 space instead of screenshot pixels.
func WithScreen(tools []provider.Tool, messages []provider.Message) []provider.Tool {
	i := slices.IndexFunc(tools, func(t provider.Tool) bool {
		return t.Kind == provider.ToolKindComputer && t.Dialect != DialectAnthropic && (t.Display == nil || t.Display.Width == 0)
	})
	if i < 0 {
		return tools
	}
	width, height := screen(messages)
	if width == 0 {
		return tools
	}
	tools = slices.Clone(tools)
	display := provider.Display{}
	if tools[i].Display != nil {
		display = *tools[i].Display
	}
	display.Width, display.Height = width, height
	tools[i].Display = &display
	return tools
}

func screen(messages []provider.Message) (int, int) {
	for _, m := range slices.Backward(messages) {
		for _, c := range slices.Backward(m.Content) {
			if c.ToolResult == nil || c.ToolResult.Kind != provider.ToolKindComputer {
				continue
			}
			for _, p := range c.ToolResult.Parts {
				if p.File == nil {
					continue
				}
				if config, _, err := image.DecodeConfig(bytes.NewReader(p.File.Content)); err == nil {
					return config.Width, config.Height
				}
			}
		}
	}
	return 0, 0
}
