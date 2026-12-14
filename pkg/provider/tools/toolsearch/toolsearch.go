// Package toolsearch adapts hosted and client-side discovery. A result may
// name tools already in the catalog or supply new function definitions.
package toolsearch

import (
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

// FunctionTool renders a client-executed tool_search tool as a plain function
// tool, for backends without a native equivalent.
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

type function struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	Strict      *bool          `json:"strict"`
	Async       *bool          `json:"async"`
}

func (f function) tool() provider.Tool {
	return provider.Tool{
		Name: f.Name, Description: f.Description, Parameters: f.Parameters,
		Strict: f.Strict, Async: f.Async,
	}
}

// Tools decodes the top-level and namespaced functions in a tool_search_output.
func Tools(payload []byte) []provider.Tool {
	var raw []struct {
		function
		Type  string     `json:"type"`
		Tools []function `json:"tools"`
	}
	if err := decodeJSON(payload, &raw); err != nil {
		return nil
	}

	var result []provider.Tool
	for _, t := range raw {
		if t.Type != "namespace" {
			if (t.Type == "function" || t.Type == "") && t.Name != "" {
				result = append(result, t.tool())
			}
			continue
		}
		if len(t.Tools) == 0 {
			continue
		}
		namespace := provider.Tool{Name: t.Name, Description: t.Description}
		for _, child := range t.Tools {
			namespace.Tools = append(namespace.Tools, child.tool())
		}
		result = append(result, namespace)
	}
	return result
}

// Tool schemas may contain numeric enums and defaults that cannot round-trip
// through float64. Keep their original numbers when loading a search result.
func decodeJSON(data []byte, value any) error {
	return jsonutil.Unmarshal(data, value)
}
