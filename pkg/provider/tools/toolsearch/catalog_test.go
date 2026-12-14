package toolsearch

import (
	"encoding/json/v2"
	"reflect"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestResolveReferencesPreservesLoadedDefinitions(t *testing.T) {
	for _, payload := range []string{
		`[{"type":"function","name":"lookup","parameters":{"type":"object"},"defer_loading":true,"strict":true,"description":"status"}]`,
		`[{"type":"namespace","name":"project","description":"project tools","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"},"defer_loading":true}]}]`,
	} {
		messages := []provider.Message{{Role: provider.MessageRoleAssistant, Content: []provider.Content{provider.ToolResultContent(provider.ToolResult{Kind: provider.ToolKindToolSearch, Payload: []byte(payload)})}}}
		resolved, err := ResolveResults(messages, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(resolved[0].Content[0].ToolResult.Payload); got != payload {
			t.Fatalf("rewrote loaded definitions: %s", got)
		}
	}
	result := provider.ToolResult{Kind: provider.ToolKindToolSearch, Payload: []byte(`[{"type":"function","name":"lookup"}]`)}
	input := []provider.Message{{Content: []provider.Content{provider.ToolResultContent(result)}}}
	resolved, err := ResolveResults(input, []provider.Tool{{Name: "lookup", Parameters: map[string]any{"type": "object"}, Async: new(true)}})
	if err != nil {
		t.Fatal(err)
	}
	var loaded []map[string]any
	json.Unmarshal(resolved[0].Content[0].ToolResult.Payload, &loaded)
	if loaded[0]["parameters"] == nil || loaded[0]["defer_loading"] != true || loaded[0]["async"] != true {
		t.Fatalf("unusable loaded tool: %v", loaded)
	}
	if string(input[0].Content[0].ToolResult.Payload) != string(result.Payload) {
		t.Fatal("mutated source references")
	}
}

func TestAsyncToolSearchPayload(t *testing.T) {
	tools := []provider.Tool{
		{Name: "lookup", Async: new(true)},
		{Name: "project", Tools: []provider.Tool{{Name: "update", Async: new(false)}, {Name: "status"}}},
	}
	payload, err := Payload(tools)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(Tools(payload), tools) {
		t.Fatalf("async declarations changed during discovery: %s", payload)
	}
}

func TestInlineSearchHistory(t *testing.T) {
	for _, execution := range []string{"server", "client"} {
		t.Run(execution, func(t *testing.T) {
			deferred := true
			options := &provider.CompleteOptions{Tools: []provider.Tool{
				{Kind: provider.ToolKindToolSearch, Execution: execution},
				{Name: "lookup", Parameters: map[string]any{"type": "object"}, Deferred: &deferred},
			}}
			messages := []provider.Message{
				provider.UserMessage("look up status"),
				{Role: provider.MessageRoleAssistant, Content: []provider.Content{
					provider.ToolCallContent(provider.ToolCall{ID: "search", Kind: provider.ToolKindToolSearch, Execution: execution, Arguments: `{"query":"lookup"}`}),
					provider.ToolResultContent(provider.ToolResult{ID: "search", Kind: provider.ToolKindToolSearch, Execution: execution, Payload: []byte(`[{"type":"function","name":"lookup"}]`)}),
					provider.ToolCallContent(provider.ToolCall{ID: "call", Name: "lookup", Arguments: `{}`}),
				}},
				provider.ToolMessage("call", "READY"),
			}
			before, _ := json.Marshal(messages)
			resolved, updated := Inline(messages, options)
			if execution == "server" {
				if len(updated.Tools) != 1 || updated.Tools[0].Name != "lookup" || len(resolved[1].Content) != 1 || resolved[1].Content[0].ToolCall.ID != "call" {
					t.Fatal("hosted fallback lost the catalog or executable call")
				}
			} else if updated.Tools[0].Kind != provider.ToolKindFunction || updated.Tools[0].Name != Name || resolved[1].Content[1].ToolResult.Parts[0].Text == "" {
				t.Fatal("client fallback lost its search function or output")
			}
			after, _ := json.Marshal(messages)
			if updated.Tools[len(updated.Tools)-1].Deferred != nil || options.Tools[1].Deferred == nil {
				t.Fatal("deferred loading leaked upstream or was removed from the original catalog")
			}
			if string(before) != string(after) || options.Tools[0].Kind != provider.ToolKindToolSearch {
				t.Fatal("mutated original search history or tools")
			}
		})
	}
}

func TestInlineNamespace(t *testing.T) {
	options := &provider.CompleteOptions{Tools: []provider.Tool{
		{Name: "tasks", Tools: []provider.Tool{{Name: "lookup", Deferred: new(true), Async: new(true)}}},
	}}
	_, adapted := Inline(nil, options)
	child := adapted.Tools[0].Tools[0]
	if child.Deferred != nil || child.Async == nil || options.Tools[0].Tools[0].Deferred == nil {
		t.Fatal("inlining must isolate namespaces and preserve execution settings")
	}
	if _, same := Inline(nil, adapted); same != adapted {
		t.Fatal("copied ordinary declarations")
	}
}

func TestLoadReferences(t *testing.T) {
	options := &provider.CompleteOptions{Tools: []provider.Tool{
		{Name: "find"},
		{Name: "crm", Tools: []provider.Tool{{Name: "lookup", Deferred: new(true)}, {Name: "update", Deferred: new(true)}}},
	}}
	history := []provider.Message{{Content: []provider.Content{provider.ToolResultContent(provider.ToolResult{
		Parts: []provider.Part{{ToolReference: "crm_lookup"}},
	})}}}
	before := LoadReferences(nil, options)
	if len(before.Tools) != 1 || before.Tools[0].Name != "find" {
		t.Fatal("exposed a deferred tool before discovery")
	}
	after := LoadReferences(history, options)
	if len(after.Tools) != 2 || len(after.Tools[1].Tools) != 1 || after.Tools[1].Tools[0].Name != "lookup" || after.Tools[1].Tools[0].Deferred != nil {
		t.Fatalf("loaded the wrong functions: %+v", after.Tools)
	}
	options.Tools = append(options.Tools, provider.Tool{Kind: provider.ToolKindToolSearch})
	mixed := LoadReferences(history, options)
	if len(mixed.Tools[1].Tools) != 2 || mixed.Tools[1].Tools[0].Deferred != nil || mixed.Tools[1].Tools[1].Deferred == nil || options.Tools[1].Tools[0].Deferred == nil {
		t.Fatal("lost an undiscovered hosted tool or mutated the original declaration")
	}
}
