package anthropic

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/adrianliechti/wingman/pkg/jsonutil"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/computeruse"
)

// Check field presence, including an explicit false defer_loading or zero
// display dimension. Older single-tool declarations still accept these.
func (t *ToolParam) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type wire ToolParam
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, (*wire)(t), jsonutil.PreserveNumbers); err != nil {
		return err
	}
	if computeruse.ToolsetName(t.Type) == "" {
		return nil
	}
	var fields map[string]jsontext.Value
	if err = json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for key := range fields {
		switch key {
		case "type", "configs", "allowed_callers", "cache_control", "strict":
		default:
			t.invalidToolsetField = key
		}
	}
	return nil
}

func validateToolsetHeaders(tools []ToolParam, headers []string) error {
	if strings.Contains(strings.Join(headers, ","), "fine-grained-tool-streaming-2025-05-14") {
		for _, t := range tools {
			if computeruse.ToolsetName(t.Type) != "" {
				return fmt.Errorf("fine-grained streaming is incompatible with toolsets")
			}
		}
	}
	return nil
}

func toToolset(t ToolParam, tools []ToolParam) (provider.Tool, error) {
	if t.invalidToolsetField != "" || t.Name != "" || t.DeferLoading || t.Strict != nil && *t.Strict || t.DisplayWidthPx != 0 || t.DisplayHeightPx != 0 {
		return provider.Tool{}, fmt.Errorf("invalid toolset definition, use configs for member settings")
	}
	if t.AllowedCallers != nil && !slices.Equal(t.AllowedCallers, []string{"direct"}) {
		return provider.Tool{}, fmt.Errorf("toolsets support only direct calls")
	}
	var configs map[string]computeruse.MemberConfig
	if len(t.Configs) > 0 {
		if err := json.Unmarshal(t.Configs, &configs, json.RejectUnknownMembers(true)); err != nil || configs == nil {
			return provider.Tool{}, fmt.Errorf("invalid toolset configs")
		}
	}
	group, err := computeruse.Toolset(t.Type, configs)
	if err != nil {
		return group, err
	}
	if group.Deferred != nil {
		if t.CacheControl != nil || !slices.ContainsFunc(tools, func(t ToolParam) bool { return strings.HasPrefix(t.Type, "tool_search_tool_") && !t.DeferLoading }) {
			return group, fmt.Errorf("deferred toolsets require tool search and cannot set cache_control")
		}
	}
	return group, nil
}

func checkToolsets(tools []provider.Tool) error {
	for _, group := range tools {
		if len(group.Tools) == 0 {
			continue
		}
		// Reject ambiguous identities on transports with flat names.
		seen := map[string]bool{}
		for _, other := range tools {
			if other.Name == group.Name && seen[other.Name] {
				return fmt.Errorf("duplicate toolset name %q", other.Name)
			}
			seen[other.Name] = true
		}
		for _, m := range group.Tools {
			if seen[group.Name+"_"+m.Name] || seen["wingman_"+group.Name+"_"+m.Name] {
				return fmt.Errorf("ambiguous flattened tool name %s_%s", group.Name, m.Name)
			}
		}
	}
	return nil
}

func convertMemberResult(b *ContentBlockParam, call provider.ToolCall) error {
	if b.Status == "running" {
		return fmt.Errorf("a toolset member cannot stay running")
	}
	failed := b.Status == "failed" || b.IsError != nil && *b.IsError
	tabs := call.Namespace == "browser" && slices.Contains([]string{"new_tab", "switch_tab", "close_tab", "list_tabs"}, call.Name)
	items, ok := b.Content.([]any)
	if !ok {
		if str, ok := b.Content.(string); ok {
			items = []any{map[string]any{"type": "text", "text": str}}
		} else if b.Content != nil {
			return fmt.Errorf("invalid member result")
		}
	}
	state, image := false, false
	for i, item := range items {
		block, _ := item.(map[string]any)
		switch block["type"] {
		case "text":
		case "image":
			image = true
		case "browser_state":
			if call.Namespace != "browser" || failed || state {
				return fmt.Errorf("unexpected browser_state")
			}
			state = true
			if err := validateBrowserState(block, call.Name); err != nil {
				return err
			}
			// Preserve tab and download metadata as untrusted function output.
			data, err := json.Marshal(block, json.Deterministic(true))
			if err != nil {
				return err
			}
			items[i] = map[string]any{"type": "text", "text": string(data)}
		default:
			return fmt.Errorf("unexpected member result content")
		}
	}
	if !failed {
		if tabs && (len(items) != 1 || !state) {
			return fmt.Errorf("%s requires exactly one browser_state", call.Name)
		}
		if (call.Name == "screenshot" || call.Name == "zoom") && !image {
			return fmt.Errorf("%s requires an image", call.Name)
		}
	}
	b.Content = items
	return nil
}

func validTabString(v any, required bool) bool {
	s, ok := v.(string)
	return ok && (!required || s != "") && utf8.RuneCountInString(s) <= 4096 && !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' })
}

func validateBrowserState(block map[string]any, member string) error {
	tabs, ok := block["tabs"].([]any)
	if !ok || len(tabs) > 100 {
		return fmt.Errorf("invalid browser_state.tabs")
	}
	active := ""
	seen := map[string]bool{}
	for _, item := range tabs {
		tab, _ := item.(map[string]any)
		id, _ := tab["tab_id"].(string)
		if !validTabString(id, true) || seen[id] || !validTabString(tab["title"], false) || !validTabString(tab["url"], false) {
			return fmt.Errorf("invalid or duplicate browser tab")
		}
		seen[id] = true
		if a, exists := tab["active"]; exists {
			value, ok := a.(bool)
			if !ok || value && active != "" {
				return fmt.Errorf("invalid active tab")
			}
			if value {
				active = id
			}
		}
	}
	if len(tabs) > 0 && active == "" {
		return fmt.Errorf("browser_state requires one active tab")
	}
	changes, _ := block["state_changes"].([]any)
	if _, exists := block["state_changes"]; exists && (len(changes) == 0 || len(changes) > 200) {
		return fmt.Errorf("invalid state_changes")
	}
	opened := map[string]bool{}
	downloads := map[string]bool{}
	for _, item := range changes {
		change, _ := item.(map[string]any)
		if change["type"] == "tab_opened" {
			id, _ := change["tab_id"].(string)
			if !seen[id] || opened[id] || len(change) != 2 {
				return fmt.Errorf("invalid tab_opened")
			}
			opened[id] = true
			continue
		}
		id, _ := change["download_id"].(string)
		kind, _ := change["type"].(string)
		if !slices.Contains([]string{"download_started", "download_completed", "download_failed"}, kind) || downloads[id] || !validTabString(id, true) || !validTabString(change["url"], true) {
			return fmt.Errorf("invalid browser download")
		}
		downloads[id] = true
		for k, v := range change {
			switch k {
			case "type", "download_id", "url":
			case "path", "error":
				if (k == "path" && kind != "download_completed") || (k == "error" && kind != "download_failed") || !validTabString(v, false) {
					return fmt.Errorf("invalid download field %q", k)
				}
			case "size_bytes":
				var size uint64
				data, _ := json.Marshal(v)
				if kind != "download_completed" || v == nil || json.Unmarshal(data, &size) != nil {
					return fmt.Errorf("invalid download size")
				}
			default:
				return fmt.Errorf("unknown download field %q", k)
			}
		}
	}
	if member == "new_tab" && (len(opened) != 1 || !opened[active]) {
		return fmt.Errorf("new_tab requires tab_opened for the active tab")
	}
	return nil
}
