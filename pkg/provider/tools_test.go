package provider

import "testing"

func TestAsyncToolSupport(t *testing.T) {
	wait := Tool{Name: "wait", Kind: ToolKindWait}
	lookup := Tool{Name: "lookup", Deferred: new(true)}
	if err := NoAsyncTools.Validate([]Tool{lookup}, nil); err != nil {
		t.Fatalf("schema discovery should be independent of execution: %v", err)
	}
	namespace := Tool{Name: "project", Tools: []Tool{{Name: "lookup", Async: new(true)}}}
	if err := AsyncByDeclaration.Validate([]Tool{namespace}, nil); err != nil {
		t.Fatal(err)
	}
	call := func(name string) Message {
		return Message{Role: MessageRoleAssistant, Content: []Content{ToolCallContent(ToolCall{ID: "a", Name: name})}}
	}
	progress := ToolMessage("a", "progress")
	progress.Content[0].ToolResult.Status = ToolResultRunning
	turn := AssistantMessage("Still working.")
	searchTools := []Tool{wait, {Name: "find"}, lookup}
	reference := func(status ToolResultStatus) Message {
		result := ToolMessage("a", "lookup")
		result.Content[0].ToolResult.Status = status
		result.Content[0].ToolResult.Parts[0].ToolReference = "lookup"
		return result
	}
	if err := AsyncByResult.Validate(searchTools, []Message{call("find"), reference(ToolResultCompleted)}); err != nil {
		t.Fatalf("the first, final result can load tools: %v", err)
	}
	if err := AsyncByResult.Validate([]Tool{wait, lookup}, []Message{call("lookup"), progress, turn, progress, turn, ToolMessage("a", "done")}); err != nil {
		t.Fatalf("valid progress across turns: %v", err)
	}
	failure := ToolMessage("a", "failed")
	failure.Content[0].ToolResult.Status = ToolResultFailed
	unknown := ToolMessage("a", "invalid")
	unknown.Content[0].ToolResult.Status = ToolResultStatus(255)
	for _, tt := range []struct {
		name    string
		mode    AsyncToolSupport
		tools   []Tool
		history []Message
	}{
		{"nested async", NoAsyncTools, []Tool{namespace}, nil},
		{"declaration with wait", AsyncByResult, []Tool{wait, namespace}, nil},
		{"unsupported wait", AsyncByDeclaration, []Tool{wait}, nil},
		{"duplicate wait", AsyncByResult, []Tool{wait, wait}, nil},
		{"short timeout", AsyncByResult, []Tool{{Name: "wait", Kind: ToolKindWait, MaxWaitSeconds: new(0)}}, nil},
		{"long timeout", AsyncByResult, []Tool{{Name: "wait", Kind: ToolKindWait, MaxWaitSeconds: new(86401)}}, nil},
		{"missing wait", AsyncByResult, []Tool{lookup}, []Message{call("lookup"), progress}},
		{"missing call", AsyncByResult, []Tool{wait, lookup}, []Message{progress}},
		{"missing declaration", AsyncByResult, []Tool{wait}, []Message{call("lookup"), progress}},
		{"running wait", AsyncByResult, []Tool{wait, lookup}, []Message{call("wait"), progress}},
		{"reference in running result", AsyncByResult, searchTools, []Message{call("find"), reference(ToolResultRunning)}},
		{"reference in late result", AsyncByResult, searchTools, []Message{call("find"), progress, turn, reference(ToolResultCompleted)}},
		{"late first progress", AsyncByResult, []Tool{wait, lookup}, []Message{call("lookup"), turn, progress}},
		{"two updates in one turn", AsyncByResult, []Tool{wait, lookup}, []Message{call("lookup"), progress, progress}},
		{"two results in one message", AsyncByResult, []Tool{wait, lookup}, []Message{call("lookup"), {Role: MessageRoleUser, Content: []Content{progress.Content[0], failure.Content[0]}}}},
		{"duplicate final", AsyncByResult, []Tool{wait, lookup}, []Message{call("lookup"), progress, turn, failure, turn, ToolMessage("a", "done")}},
		{"already final", AsyncByResult, []Tool{wait, lookup}, []Message{call("lookup"), ToolMessage("a", "done"), progress}},
		{"already failed", AsyncByResult, []Tool{wait, lookup}, []Message{call("lookup"), progress, turn, failure, turn, progress}},
		{"unknown status", NoAsyncTools, nil, []Message{call("lookup"), unknown}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.mode.Validate(tt.tools, tt.history); err == nil {
				t.Fatal("invalid async request accepted")
			}
		})
	}
}

func TestToolFlattenRoundTrip(t *testing.T) {
	tools := []Tool{
		{Name: "plain_tool"},
		{Name: "mcp__weather__", Tools: []Tool{
			{Name: "get_weather"},
			{Name: "get_forecast"},
		}},
	}

	flat := FlattenTools(tools)
	if len(flat) != 3 {
		t.Fatalf("expected 3 flattened tools, got %d: %+v", len(flat), flat)
	}
	if flat[1].Name != "mcp__weather___get_weather" || flat[1].Namespace != "mcp__weather__" {
		t.Fatalf("unexpected flattened tool: %+v", flat[1])
	}

	aliases := ToolAliases(tools)
	if len(aliases) != 2 {
		t.Fatalf("expected 2 aliases, got %d: %+v", len(aliases), aliases)
	}

	call := UnflattenToolCall(aliases, ToolCall{ID: "call_1", Name: "mcp__weather___get_weather"})
	if call.Name != "get_weather" || call.Namespace != "mcp__weather__" {
		t.Fatalf("unexpected unflattened call: %+v", call)
	}

	if name := FlattenToolName(call); name != "mcp__weather___get_weather" {
		t.Fatalf("round trip mismatch: got %q", name)
	}

	plain := UnflattenToolCall(aliases, ToolCall{ID: "call_2", Name: "plain_tool"})
	if plain.Name != "plain_tool" || plain.Namespace != "" {
		t.Fatalf("plain call should pass through: %+v", plain)
	}

	if name := FlattenToolName(plain); name != "plain_tool" {
		t.Fatalf("plain name should pass through: got %q", name)
	}
}
