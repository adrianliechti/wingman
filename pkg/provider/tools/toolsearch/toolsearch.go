// Package toolsearch adapts hosted and client-side discovery. A result may
// name tools already in the catalog or supply new function definitions.
package toolsearch

import (
	"encoding/json/v2"

	"github.com/adrianliechti/wingman/pkg/jsonutil"
	"github.com/adrianliechti/wingman/pkg/provider"
)

const Name = "tool_search"

// Result translates a finished Responses tool_search_output. An incomplete
// search is terminal and must not make its partial definitions available.
func Result(id, execution, status string, payload []byte) provider.ToolResult {
	result := provider.ToolResult{ID: id, Kind: provider.ToolKindToolSearch, Execution: execution, Payload: payload}
	if status == "incomplete" {
		result.Status = provider.ToolResultFailed
		result.Payload = nil
	}
	return result
}

// Output maps a terminal search back to the Responses status and tools array.
func Output(result provider.ToolResult) (status string, tools []byte) {
	if result.Status == provider.ToolResultFailed {
		return "incomplete", []byte("[]")
	}
	if len(result.Payload) == 0 {
		return "completed", []byte("[]")
	}
	return "completed", result.Payload
}

// FunctionTool preserves a client-owned search as a callable function.
func FunctionTool(t provider.Tool) provider.Tool {
	description := t.Description

	if description == "" {
		description = "Search for additional tools that are available but not yet loaded. " +
			"Returns tool definitions that can be called afterwards."
	}

	parameters := t.Parameters

	if len(parameters) == 0 {
		parameters = map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "What kind of tool is needed.",
				},
			},
			"required": []string{"query"},
		}
	}

	return provider.Tool{
		Name:        Name,
		Description: description,
		Parameters:  parameters,
	}
}

// Use one wire shape for search outputs and replay. A namespace contains
// individual function or custom tool definitions.
type definition struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Parameters  map[string]any `json:"parameters,omitzero"`
	Format      *format        `json:"format,omitzero"`
	Strict      *bool          `json:"strict,omitzero"`
	Async       *bool          `json:"async,omitzero"`
	Deferred    bool           `json:"defer_loading,omitzero"`
	Tools       []definition   `json:"tools,omitempty"`
}

type format struct {
	Type       string `json:"type"`
	Syntax     string `json:"syntax,omitzero"`
	Definition string `json:"definition,omitzero"`
}

func definitions(tools []provider.Tool) []definition {
	result := make([]definition, 0, len(tools))
	for _, t := range tools {
		d := definition{Name: t.Name, Description: t.Description}
		if len(t.Tools) > 0 {
			d.Type, d.Tools = "namespace", definitions(t.Tools)
		} else {
			d.Type = "function"
			if t.Kind == provider.ToolKindCustom {
				d.Type, d.Format = "custom", (*format)(t.Format)
			}
			d.Deferred, d.Strict, d.Async, d.Parameters = true, t.Strict, t.Async, t.Parameters
		}
		result = append(result, d)
	}
	return result
}

func Payload(tools []provider.Tool) ([]byte, error) {
	return json.Marshal(definitions(tools), json.Deterministic(true))
}

// Tools decodes only supported declarations. Preserve numbers in opaque schemas.
func Tools(payload []byte) []provider.Tool {
	var raw []definition
	if jsonutil.Unmarshal(payload, &raw) != nil {
		return nil
	}
	return decode(raw, false)
}

func decode(defs []definition, nested bool) []provider.Tool {
	var tools []provider.Tool
	for _, d := range defs {
		if d.Name == "" {
			continue
		}
		t := provider.Tool{Name: d.Name, Description: d.Description}
		switch d.Type {
		case "namespace":
			if nested {
				continue
			}
			t.Tools = decode(d.Tools, true)
			if len(t.Tools) == 0 {
				continue
			}
		case "", "function", "custom":
			t.Parameters, t.Strict, t.Async = d.Parameters, d.Strict, d.Async
			if d.Type == "custom" {
				t.Kind, t.Format = provider.ToolKindCustom, (*provider.ToolFormat)(d.Format)
			}
		default:
			continue
		}
		tools = append(tools, t)
	}
	return tools
}
