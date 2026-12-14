package google

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/internal/toolid"
	"github.com/adrianliechti/wingman/pkg/provider/tools/toolsearch"

	"google.golang.org/genai/interactions/models/interactions"
)

// Interactions requires the server search declaration on every turn with
// deferred tools. Client retrieval cannot be mixed with server retrieval.
// A foreign hosted trace lacks the signed steps needed for stateless replay.
func nativeToolSearch(model string, messages []provider.Message, options *provider.CompleteOptions) bool {
	if options == nil {
		return false
	}
	switch strings.TrimPrefix(model, "models/") {
	case "gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen", "gemini-4-argon",
		"gemini-3.8-flash", "gemini-3.6-flash":
	default:
		return false
	}
	var hosted, client bool
	for _, t := range options.Tools {
		if t.Kind == provider.ToolKindToolSearch {
			if t.Execution == "client" {
				client = true
			} else {
				hosted = true
			}
		}
	}
	if hosted && client {
		return false
	}
	matches := func(execution string) bool {
		if execution == "client" {
			return client
		}
		return hosted
	}
	pending := map[string]bool{}
	for _, message := range messages {
		for _, part := range message.Content {
			if call := part.ToolCall; call != nil && call.Kind == provider.ToolKindToolSearch {
				if !matches(call.Execution) {
					return false
				}
				if hosted {
					if _, ok := toolid.ParseSearchID(call.ID); !ok {
						return false
					}
					pending[call.ID] = true
				}
			}
			if result := part.ToolResult; result != nil && result.Kind == provider.ToolKindToolSearch {
				if !matches(result.Execution) {
					return false
				}
				if hosted {
					if !pending[result.ID] || result.Status != provider.ToolResultCompleted {
						return false
					}
					delete(pending, result.ID)
				}
			}
		}
	}
	return len(pending) == 0
}

func searchTool(t provider.Tool) interactions.Tool {
	search := interactions.ToolSearch{}
	if t.Execution == "client" {
		fn := toolsearch.FunctionTool(t)
		search.Execution = new(interactions.ExecutionClient)
		search.Name, search.Description, search.Parameters = &fn.Name, &fn.Description, fn.Parameters
	}
	return interactions.NewTool(search)
}

func searchCallStep(call *provider.ToolCall) (interactions.Step, error) {
	id, ok := toolid.ParseSearchID(call.ID)
	if !ok {
		return interactions.Step{}, fmt.Errorf("gemini: missing hosted search signatures")
	}
	step := interactions.ToolSearchCallStep{ID: id.ID, Signature: &id.Call}
	if err := json.Unmarshal([]byte(call.Arguments), &step.Arguments); err != nil {
		return interactions.Step{}, err
	}
	return interactions.NewStep(step), nil
}

func searchResultStep(result *provider.ToolResult) (interactions.Step, error) {
	var functions []interactions.Function
	for _, t := range provider.FlattenTools(toolsearch.Tools(result.Payload)) {
		fn := interactions.Function{Name: &t.Name}
		if t.Description != "" {
			fn.Description = &t.Description
		}
		if t.Parameters != nil {
			fn.Parameters = t.Parameters
		}
		functions = append(functions, fn)
	}
	if result.Execution != "client" {
		id, ok := toolid.ParseSearchID(result.ID)
		if !ok {
			return interactions.Step{}, fmt.Errorf("gemini: missing hosted search signatures")
		}
		return interactions.NewStep(interactions.ToolSearchResultStep{
			CallID: id.ID, Signature: &id.Result, Result: functions,
		}), nil
	}
	step := interactions.FunctionResultStep{CallID: result.ID, Name: new(toolsearch.Name)}
	switch {
	case result.Status == provider.ToolResultFailed:
		step.IsError = new(true)
		step.Result = interactions.NewFunctionResultStepResultUnion("Tool search did not complete.")
	case len(functions) == 0:
		step.Result = interactions.NewFunctionResultStepResultUnion("No tools found.")
	default:
		var parts []interactions.FunctionResultSubcontent
		for _, fn := range functions {
			parts = append(parts, interactions.NewFunctionResultSubcontent(fn))
		}
		step.Result = interactions.NewFunctionResultStepResultUnion(parts)
	}
	return interactions.NewStep(step), nil
}

// Pair the two signed steps before publishing the hosted search. Their
// signatures must round-trip even through APIs with only a shared call ID.
func (s *interactionState) searchOutput(result *interactions.ToolSearchResultStep) (*provider.Completion, error) {
	call := s.searches[result.CallID]
	if call == nil {
		return nil, fmt.Errorf("gemini: search result without a call %q", result.CallID)
	}
	delete(s.searches, result.CallID)
	id := toolid.SearchID{ID: call.ID, Call: value(call.Signature), Result: value(result.Signature)}.Encode()
	arguments, err := json.Marshal(call.Arguments)
	if err != nil {
		return nil, err
	}
	var definitions []provider.Tool
	for _, fn := range result.Result {
		// Gemini lists a declared function as "default_api:<name>".
		t := provider.Tool{Name: strings.TrimPrefix(value(fn.Name), "default_api:"), Description: value(fn.Description)}
		if fn.Parameters != nil {
			t.Parameters, _ = fn.Parameters.(map[string]any)
		}
		definitions = append(definitions, t)
	}
	payload, err := toolsearch.Payload(definitions)
	if err != nil {
		return nil, err
	}
	payload, err = toolsearch.ResolvePayload(payload, s.options.Tools)
	if err != nil {
		return nil, err
	}
	delta := s.completion()
	delta.Message.Content = []provider.Content{
		provider.ToolCallContent(provider.ToolCall{
			ID: id, Name: toolsearch.Name, Kind: provider.ToolKindToolSearch, Execution: "server", Arguments: string(arguments),
		}),
		provider.ToolResultContent(toolsearch.Result(id, "server", "completed", payload)),
	}
	return delta, nil
}
