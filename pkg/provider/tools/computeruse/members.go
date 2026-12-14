package computeruse

import (
	"encoding/json/v2"
	"fmt"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
)

const (
	ComputerToolset = "computer_toolset_20260801"
	BrowserToolset  = "browser_toolset_20260801"
	DialectGemini   = "gemini"
)

type MemberConfig struct {
	Enabled      *bool `json:"enabled,omitzero"`
	DeferLoading bool  `json:"defer_loading,omitzero"`
}

func ToolsetName(version string) string {
	switch version {
	case BrowserToolset:
		return "browser"
	case ComputerToolset:
		return "computer"
	}
	return ""
}

// A toolset is one namespace. Every enabled member is loaded together.
func Toolset(version string, configs map[string]MemberConfig) (provider.Tool, error) {
	group := provider.Tool{Name: ToolsetName(version), Dialect: DialectAnthropic}
	var members []provider.Tool
	switch version {
	case ComputerToolset:
		group.Description = "Control the desktop. Use pixels of the full screenshot. Actions run in order."
		members = desktopMembers()
	case BrowserToolset:
		group.Description = "Control browser tabs. Use viewport pixels or references returned by read_page or find. Actions run in order."
		members = browserMembers()
	default:
		return group, fmt.Errorf("unknown toolset %q", version)
	}
	for name := range configs {
		if !slices.ContainsFunc(members, func(m provider.Tool) bool { return m.Name == name }) {
			return group, fmt.Errorf("unknown %s member %q", group.Name, name)
		}
	}
	for _, m := range members {
		cfg := configs[m.Name]
		switch m.Name {
		case "read_console", "read_network", "file_upload", "javascript_exec":
			if cfg.Enabled == nil {
				continue
			}
		}
		if cfg.Enabled != nil && !*cfg.Enabled {
			continue
		}
		if len(group.Tools) != 0 && (group.Deferred != nil) != cfg.DeferLoading {
			return group, fmt.Errorf("all enabled %s members must have the same defer_loading", group.Name)
		}
		if cfg.DeferLoading {
			group.Deferred = new(true)
		}
		group.Tools = append(group.Tools, m)
	}
	if len(group.Tools) == 0 {
		return group, fmt.Errorf("no enabled %s members", group.Name)
	}
	return group, nil
}

type schema = map[string]any

func object(props schema, required ...string) schema {
	if props == nil {
		props = schema{}
	}
	s := schema{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func member(name, description string, props schema, required ...string) provider.Tool {
	return provider.Tool{Name: name, Description: description, Parameters: object(props, required...), Strict: new(false)}
}

func enum(values ...string) schema { return schema{"type": "string", "enum": values} }
func text() schema                 { return schema{"type": "string"} }
func number(max int) schema        { return schema{"type": "number", "minimum": 0, "maximum": max} }
func integer(low, high int) schema { return schema{"type": "integer", "minimum": low, "maximum": high} }
func pixels(size int) schema {
	return schema{"type": "array", "items": schema{"type": "integer", "minimum": 0}, "minItems": size, "maxItems": size}
}
func stringsList() schema { return schema{"type": "array", "items": text(), "minItems": 1} }

var clicks = []string{"left_click", "right_click", "middle_click", "double_click", "triple_click"}

func desktopMembers() []provider.Tool {
	m := []provider.Tool{
		member("screenshot", "Capture the full desktop.", nil),
		member("zoom", "Inspect a rectangle [x0,y0,x1,y1] in full screenshot pixels.", schema{"region": pixels(4)}, "region"),
		member("left_click_drag", "Drag between two points with optional modifier keys.", schema{"start_coordinate": pixels(2), "coordinate": pixels(2), "text": text()}, "start_coordinate", "coordinate"),
		member("mouse_move", "Move to [x,y] in screenshot pixels.", schema{"coordinate": pixels(2)}, "coordinate"),
		member("left_mouse_down", "Press the left button at the cursor.", nil),
		member("left_mouse_up", "Release the left button.", nil),
		member("cursor_position", "Report the cursor position.", nil),
		member("scroll", "Scroll by wheel clicks at [x,y] or at the cursor.", schema{"coordinate": pixels(2), "text": text(), "scroll_direction": enum("up", "down", "left", "right"), "scroll_amount": schema{"type": "integer", "minimum": 1}}, "scroll_direction", "scroll_amount"),
		member("type", "Type literal text.", schema{"text": text()}, "text"),
		member("key", "Press a key or chord.", schema{"text": text(), "repeat": integer(1, 100)}, "text"),
		member("hold_key", "Hold a key or chord for a duration in seconds.", schema{"text": text(), "duration": number(300)}, "text", "duration"),
		member("wait", "Pause for a duration in seconds.", schema{"duration": number(300)}, "duration"),
	}
	for _, name := range clicks {
		m = append(m, member(name, "Click at [x,y] in full screenshot pixels or at the current cursor. Optional text specifies modifier keys.", schema{"coordinate": pixels(2), "text": text()}))
	}
	return m
}

func browserMembers() []provider.Tool {
	px := schema{"type": "integer", "minimum": 0}
	point := object(schema{"type": enum("coordinate"), "x": px, "y": px}, "type", "x", "y")
	ref := object(schema{"type": enum("ref"), "ref": schema{"type": "string", "minLength": 1}}, "type", "ref")
	target := schema{"anyOf": []any{point, ref}}
	tab := schema{"type": "string", "minLength": 1, "maxLength": 4096, "description": "Tab identifier. Defaults to the active tab."}
	m := []provider.Tool{
		member("navigate", "Navigate to a web URL or use back, forward, reload.", schema{"url": text()}, "url"),
		member("screenshot", "Capture the browser viewport.", nil),
		member("zoom", "Inspect [x0,y0,x1,y1] in viewport pixels.", schema{"region": pixels(4)}, "region"),
		member("hover", "Hover over the target.", schema{"target": target}, "target"),
		member("left_click_drag", "Drag from one position to another.", schema{"from": point, "target": point}, "from", "target"),
		member("left_mouse_down", "Press the left mouse button.", schema{"target": point}, "target"),
		member("left_mouse_up", "Release the left mouse button.", schema{"target": point}, "target"),
		member("mouse_move", "Move the mouse.", schema{"target": point}, "target"),
		member("scroll", "Scroll at a viewport position.", schema{"target": point, "scroll_direction": enum("up", "down", "left", "right"), "scroll_amount": integer(1, 10)}, "target", "scroll_direction"),
		member("scroll_to", "Scroll a referenced element into view.", schema{"target": ref}, "target"),
		member("type", "Type literal text.", schema{"text": text()}, "text"),
		member("key", "Press a key, chord, or sequence.", schema{"text": text(), "repeat": integer(1, 100)}, "text"),
		member("hold_key", "Hold a key for a duration in seconds.", schema{"text": text(), "duration": number(30)}, "text", "duration"),
		member("wait", "Pause for a duration in seconds.", schema{"duration": number(30)}, "duration"),
		member("read_page", "Read the accessibility tree with element references.", schema{"filter": enum("interactive", "all"), "depth": schema{"type": "integer", "minimum": 1}, "ref": text()}),
		member("find", "Find elements by description.", schema{"query": text()}, "query"),
		member("get_page_text", "Read visible page text.", nil),
		member("form_input", "Set the value of a form element.", schema{"target": ref, "value": schema{"anyOf": []any{text(), schema{"type": "number"}, schema{"type": "boolean"}}}}, "target", "value"),
		member("file_upload", "Select files using paths or staged document IDs or both.", schema{"target": ref, "paths": stringsList(), "document_ids": stringsList()}, "target"),
		member("read_console", "Read console entries.", nil),
		member("read_network", "Read network activity.", nil),
		member("javascript_exec", "Evaluate JavaScript in the page.", schema{"text": text()}, "text"),
	}
	for _, name := range clicks {
		m = append(m, member(name, "Click a viewport coordinate or element reference.", schema{"target": target, "modifiers": text()}, "target"))
	}
	for _, tool := range m {
		tool.Parameters["properties"].(schema)["tab_id"] = tab
	}
	return append(m,
		member("list_tabs", "List browser tabs.", nil),
		member("new_tab", "Open a tab.", nil),
		member("switch_tab", "Activate a tab.", schema{"tab_id": tab}, "tab_id"),
		member("close_tab", "Close a tab.", schema{"tab_id": tab}, "tab_id"))
}

// ValidateMember checks the actual declaration before exposing a completed
// client action, including constraints a generation backend may have removed.
func ValidateMember(t provider.Tool, args string) error {
	if args == "" {
		args = "{}"
	}
	var input map[string]any
	s, err := compile(t.Parameters)
	if err != nil {
		return err
	}
	if json.Unmarshal([]byte(args), &input) != nil || input == nil || s.Validate(input) != nil {
		return provider.InvalidResponse("invalid arguments for %s", t.Name)
	}
	if t.Name == "file_upload" && input["paths"] == nil && input["document_ids"] == nil {
		return provider.InvalidResponse("file_upload requires paths or document_ids")
	}
	return nil
}
