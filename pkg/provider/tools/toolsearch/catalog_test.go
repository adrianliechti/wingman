package toolsearch

import (
	"encoding/json/v2"
	"reflect"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestAsyncToolSearchPayload(t *testing.T) {
	tools := []provider.Tool{
		{Name: "lookup", Async: new(true)},
		{Kind: provider.ToolKindCustom, Name: "query", Format: &provider.ToolFormat{Type: "grammar", Syntax: "regex", Definition: "[a-z]+"}},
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
			s := newSession(messages, options)
			resolved := s.history(messages)
			updated := s.request(true)
			if s.active || len(resolved) != 5 || resolved[2].Role != provider.MessageRoleUser || resolved[2].Content[0].ToolResult.Parts[0].Text != "Loaded functions: lookup" || resolved[3].Content[0].ToolCall.ID != "call" {
				t.Fatalf("lost discovery pair or executable call: %+v", resolved)
			}
			if execution == "client" && (updated.Tools[0].Name != Name || updated.Tools[0].Kind != provider.ToolKindFunction) {
				t.Fatal("client search not exposed as function")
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

func TestDiscoveredNamespace(t *testing.T) {
	group := provider.Tool{Name: "crm", Description: "original", Tools: []provider.Tool{
		{Name: "read", Deferred: new(true), Strict: new(true)},
		{Name: "list"},
	}}
	opts := &provider.CompleteOptions{Tools: []provider.Tool{group}}
	replay := []provider.Message{{Role: provider.MessageRoleUser, Content: []provider.Content{
		provider.ToolResultContent(Result("s", "client", "completed", []byte(`[{"type":"namespace","name":"crm","tools":[{"name":"read","strict":false},{"name":"write","async":true}]}]`))),
	}}}
	s := newSession(replay, opts)
	s.history(replay)
	tools := s.request(true).Tools
	if len(tools) != 1 || tools[0].Description != "original" || len(tools[0].Tools) != 3 {
		t.Fatalf("fragmented namespace: %+v", tools)
	}
	children := tools[0].Tools
	if !*children[0].Strict || children[2].Name != "write" || !*children[2].Async || children[2].Parameters["type"] != "object" || len(group.Tools) != 2 {
		t.Fatalf("lost or replaced a declaration: %+v", children)
	}
}

func TestAdditionalToolsDiscovery(t *testing.T) {
	opts := catalog()
	group := &opts.Tools[2]
	add := &provider.AdditionalTools{ID: "extra", Tools: []provider.Tool{*group, {Name: "eager"}}}
	group.InputScoped = true
	in := []provider.Message{{Content: []provider.Content{{AdditionalTools: add}}}}
	s := newSession(in, opts)
	input := s.history(in)
	if len(input) != 1 || len(input[0].Content[0].AdditionalTools.Tools) != 1 || input[0].Content[0].AdditionalTools.Tools[0].Name != "eager" {
		t.Fatal("lost eager tool or exposed deferred namespace before search")
	}
	s.loaded["crm_read"] = true
	tools := s.request(true).Tools
	if len(tools) != 3 || tools[1].InputScoped || len(tools[1].Tools) != 1 || tools[1].Tools[0].Name != "read" {
		t.Fatalf("discovered member missing from request-wide tools: %+v", tools)
	}
	if !group.InputScoped || len(add.Tools) != 2 {
		t.Fatal("modified caller catalog")
	}
}

func TestDeferredPatchTool(t *testing.T) {
	format := &provider.ToolFormat{Type: "grammar", Syntax: "lark", Definition: "start: x"}
	opts := &provider.CompleteOptions{Tools: []provider.Tool{
		{Kind: provider.ToolKindToolSearch},
		{Name: "apply_patch", Kind: provider.ToolKindCustom, Format: format, Deferred: new(true)},
	}}
	s := newSession(nil, opts)
	if first := s.request(true); len(first.Tools) != 1 || first.Tools[0].Name != "search_tools" {
		t.Fatalf("exposed editor before search: %+v", first.Tools)
	}
	result, err := s.run(t.Context(), provider.ToolCall{ID: "s", Arguments: `{"query":"apply_patch"}`})
	if err != nil {
		t.Fatal(err)
	}
	found := Tools(result.Payload)
	if len(found) != 1 || found[0].Kind != provider.ToolKindCustom || !reflect.DeepEqual(found[0].Format, format) {
		t.Fatalf("lost custom declaration: %s", result.Payload)
	}
	s.functionResult(result)
	if next := s.request(true); len(next.Tools) != 1 || next.Tools[0].Kind != provider.ToolKindCustom || next.Tools[0].Format != format {
		t.Fatalf("lost editor after discovery: %+v", next.Tools)
	}
}

func TestClientIntroducedPatch(t *testing.T) {
	payload := []byte(`[{"type":"custom","name":"apply_patch","format":{"type":"grammar","syntax":"lark","definition":"start: patch"}},{"type":"namespace","name":"other","tools":[{"type":"custom","name":"apply_patch"}]}]`)
	replay := []provider.Message{{Role: provider.MessageRoleUser, Content: []provider.Content{
		provider.ToolResultContent(Result("s", "client", "completed", payload)),
	}}}
	s := newSession(replay, &provider.CompleteOptions{})
	s.history(replay)
	tools := s.request(true).Tools
	if len(tools) != 2 || tools[0].Kind != provider.ToolKindCustom || tools[0].Format == nil || tools[0].Format.Definition != "start: patch" || tools[1].Tools[0].Kind != provider.ToolKindCustom {
		t.Fatalf("incorrect freeform declarations: %+v", tools)
	}

}
