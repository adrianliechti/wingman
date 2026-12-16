package tools

import (
	"context"
	"encoding/json/v2"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestAsyncReplay(t *testing.T) {
	call := func(id string) provider.Content {
		return provider.ToolCallContent(provider.ToolCall{ID: id, Name: "lookup", Async: true})
	}
	result := func(id string, status provider.ToolResultStatus, text string) provider.Content {
		return provider.ToolResultContent(provider.ToolResult{ID: id, Status: status, Parts: []provider.Part{{Text: text}}})
	}
	messages := []provider.Message{
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{call("first"), call("second")}},
		provider.UserMessage("Another question"),
		provider.AssistantMessage("Another answer"),
		{Role: provider.MessageRoleUser, Content: []provider.Content{result("second", provider.ToolResultFailed, "failure")}},
	}
	options := &provider.CompleteOptions{Tools: []provider.Tool{{Name: "lookup", Async: new(true)}}}
	before, _ := json.Marshal(messages)
	input, adapted, _, err := (Adapter{}).prepare(messages, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(input) != 4 || len(input[1].Content) != 3 || input[1].Content[2].Text != "Another question" {
		t.Fatalf("unexpected pair order: %+v", input)
	}
	a, b := input[1].Content[0].ToolResult, input[1].Content[1].ToolResult
	if a.ID != "first" || !strings.Contains(a.Parts[0].Text, "still running") || b.ID != "second" || b.Status != provider.ToolResultFailed || b.Parts[0].Text != "failure" {
		t.Fatalf("mixed up results: %+v, %+v", a, b)
	}
	if input[3].Text() == "" || strings.Contains(input[3].Text(), "failure") {
		t.Fatal("late tool data became user instructions or lost a turn")
	}
	after, _ := json.Marshal(messages)
	if string(before) != string(after) || options.Tools[0].Async == nil || adapted.Tools[0].Async != nil {
		t.Fatal("input changed or async declaration leaked upstream")
	}
	for _, extra := range []provider.Message{
		provider.ToolMessage("second", "again"),
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{call("first")}},
	} {
		if _, _, _, err := (Adapter{}).prepare(append(messages, extra), options); err == nil {
			t.Fatal("accepted a duplicate result or call")
		}
	}
}

func TestAsyncWait(t *testing.T) {
	tools := []provider.Tool{{Name: "lookup"}, {Kind: provider.ToolKindWait, Name: "wait", MaxWaitSeconds: new(7)}}
	options := &provider.CompleteOptions{Tools: tools}
	start := provider.ToolMessage("a", "started")
	start.Content[0].ToolResult.Status = provider.ToolResultRunning
	history := []provider.Message{
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "a", Name: "lookup"})}},
		start,
	}
	input, adapted, _, err := (Adapter{Async: provider.AsyncByDeclaration}).prepare(history, options)
	if err != nil {
		t.Fatal(err)
	}
	wait := adapted.Tools[1]
	if wait.Kind != provider.ToolKindFunction || wait.Name != "wait" || wait.Strict == nil || *wait.Strict || wait.Parameters["properties"].(map[string]any)["timeout_seconds"].(map[string]any)["maximum"] != 7 {
		t.Fatalf("lost wait limit: %v", wait)
	}
	if input[1].Content[0].ToolResult.Status == provider.ToolResultRunning || history[1].Content[0].ToolResult.Status != provider.ToolResultRunning {
		t.Fatal("status leaked between upstreams")
	}
	paired, original, _, err := (Adapter{Async: provider.AsyncByResult}).prepare(history, options)
	if err != nil || original.Tools[1].Kind != provider.ToolKindFunction || paired[1].Content[0].ToolResult.Status == provider.ToolResultRunning || !strings.Contains(paired[1].Content[0].ToolResult.Parts[2].Text, "Call wait") {
		t.Fatalf("wait did not use the shared function adapter: %v", err)
	}
	options.Tools = tools[:1]
	if _, _, _, err := (Adapter{}).prepare(history, options); err == nil {
		t.Fatal("running result without wait was accepted")
	}
}

func TestAsyncStreamAndSnapshot(t *testing.T) {
	options := &provider.CompleteOptions{Tools: []provider.Tool{
		{Name: "tasks", Tools: []provider.Tool{{Name: "run", Async: new(true)}}},
		{Name: "run"},
	}}
	next := func(_ context.Context, _ []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		if opts.Tools[0].Tools[0].Async != nil || options.Tools[0].Tools[0].Async == nil {
			t.Fatal("nested declarations were not isolated")
		}
		content := func() []provider.Content {
			return []provider.Content{
				provider.ToolCallContent(provider.ToolCall{Namespace: "tasks", Name: "run", ID: "a"}),
				provider.ToolCallContent(provider.ToolCall{Name: "run", ID: "b"}),
			}
		}
		return func(yield func(*provider.Completion, error) bool) {
			original := content()
			if yield(&provider.Completion{Message: &provider.Message{Content: original}}, nil) {
				yield(&provider.Completion{Output: original}, nil)
			}
			if original[0].ToolCall.Async {
				t.Fatal("adapter changed a reusable upstream call")
			}
		}
	}
	var count int
	for delta, err := range (Adapter{}).Complete(t.Context(), nil, options, next) {
		if err != nil {
			t.Fatal(err)
		}
		content := delta.Output
		if delta.Message != nil {
			content = delta.Message.Content
		}
		if !content[0].ToolCall.Async || content[1].ToolCall.Async {
			t.Fatalf("wrong async flags: %v", content)
		}
		count++
	}
	if count != 2 {
		t.Fatalf("got %d deltas", count)
	}
}

func TestAsyncDynamicDeclarations(t *testing.T) {
	lookup := provider.Tool{Name: "lookup", Async: new(true), InputScoped: true}
	addition := &provider.AdditionalTools{ID: "at_1", Tools: []provider.Tool{lookup}}
	history := []provider.Message{{Content: []provider.Content{{AdditionalTools: addition}}}}
	options := &provider.CompleteOptions{Tools: []provider.Tool{lookup}}
	adapter := Adapter{}
	input, opts, names, err := adapter.prepare(history, options)
	if err != nil {
		t.Fatal(err)
	}
	got := input[0].Content[0].AdditionalTools
	if got.ID != addition.ID || got.Tools[0].Async != nil || opts.Tools[0].Async != nil || !names["lookup"] || addition.Tools[0].Async == nil {
		t.Fatal("positional declaration was lost, mutated or leaked async")
	}

	history = []provider.Message{{Role: provider.MessageRoleUser, Content: []provider.Content{
		provider.ToolResultContent(provider.ToolResult{ID: "search", Kind: provider.ToolKindToolSearch, Execution: "client",
			Payload: []byte(`[{"type":"function","name":"lookup","parameters":{"type":"object"},"async":true}]`)}),
	}}}
	next := func(_ context.Context, input []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		if len(input) != 1 || len(opts.Tools) != 1 || opts.Tools[0].Name != "lookup" || opts.Tools[0].Async != nil {
			t.Fatalf("new async declaration was not adapted: %v", opts.Tools)
		}
		return func(yield func(*provider.Completion, error) bool) {
			yield(&provider.Completion{Output: []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "c", Name: "lookup"})}}, nil)
		}
	}
	for delta, err := range adapter.Complete(t.Context(), history, nil, next) {
		if err != nil || !delta.Output[0].ToolCall.Async {
			t.Fatalf("missing async call metadata: %v %v", delta, err)
		}
	}
}

func TestAllowedCallsAndSnapshots(t *testing.T) {
	for _, native := range []bool{false, true} {
		opts := &provider.CompleteOptions{
			Tools:       []provider.Tool{{Name: "fs", Tools: []provider.Tool{{Name: "read"}, {Name: "write"}}}},
			ToolOptions: &provider.ToolOptions{Choice: provider.ToolChoiceAuto, Allowed: []string{"fs_read"}},
		}
		next := func(_ context.Context, _ []provider.Message, request *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
			if n := len(request.Tools[0].Tools); (!native && n != 1) || (native && n != 2) {
				t.Fatalf("unexpected declarations for native=%t: %+v", native, request.Tools)
			}
			return func(yield func(*provider.Completion, error) bool) {
				for _, call := range []provider.ToolCall{{ID: "a", Namespace: "fs", Name: "read"}, {ID: "a", Arguments: "{}"}} {
					if !yield(&provider.Completion{Message: &provider.Message{Content: []provider.Content{provider.ToolCallContent(call)}}}, nil) {
						return
					}
				}
				yield(&provider.Completion{Output: []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "a", Namespace: "fs", Name: "write"})}}, nil)
			}
		}
		count := 0
		var failed error
		for delta, err := range (Adapter{NativeAllowed: native}).Complete(t.Context(), nil, opts, next) {
			if err != nil {
				failed = err
				break
			}
			if delta.Output != nil {
				t.Fatal("disallowed final call was forwarded")
			}
			count++
		}
		if count != 2 || provider.KindFromError(failed) != provider.ErrorKindInternal || len(opts.Tools[0].Tools) != 2 {
			t.Fatalf("native=%t: count=%d failure=%v options=%v", native, count, failed, opts)
		}
	}
}

func TestClientFunctionsOnEveryAttempt(t *testing.T) {
	editor := provider.Tool{Kind: provider.ToolKindCustom, Name: "apply_patch", Format: &provider.ToolFormat{Type: "text"}, Async: new(true), InputScoped: true}
	opts := &provider.CompleteOptions{Tools: []provider.Tool{
		editor, {Kind: provider.ToolKindShell, Name: "shell"}, {Kind: provider.ToolKindShell, Name: "local_shell"},
		{Kind: provider.ToolKindShell, Name: "bash"}, {Kind: provider.ToolKindTextEditor, Name: "str_replace_based_edit_tool", MaxCharacters: 40},
	}}
	input := []provider.Message{
		{Content: []provider.Content{{AdditionalTools: &provider.AdditionalTools{ID: "position", Tools: []provider.Tool{editor}}}}},
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "id", Name: "shell", Kind: provider.ToolKindShell, Arguments: `{"commands":["pwd"]}`})}},
		{Role: provider.MessageRoleUser, Content: []provider.Content{provider.ToolResultContent(provider.ToolResult{ID: "id", Kind: provider.ToolKindShell, Status: provider.ToolResultFailed, Parts: []provider.Part{{Text: "denied"}}})}},
	}
	snapshot := func() string {
		data, err := json.Marshal([]any{opts.Tools, input}, json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	before := snapshot()
	for _, a := range []Adapter{{Async: provider.AsyncByDeclaration, FunctionErrorsAsText: true}, {}, {Async: provider.AsyncByResult}} {
		messages, got, _, err := a.prepare(input, opts)
		if err != nil {
			t.Fatal(err)
		}
		for i, tool := range got.Tools {
			if tool.Kind != provider.ToolKindFunction || tool.Name != opts.Tools[i].Name || tool.Strict == nil || *tool.Strict || tool.Parameters == nil || tool.Format != nil {
				t.Fatalf("expected ordinary function: %+v", tool)
			}
		}
		pos := messages[0].Content[0].AdditionalTools
		if pos.ID != "position" || pos.Tools[0].Kind != provider.ToolKindFunction || (pos.Tools[0].Async != nil) != (a.Async == provider.AsyncByDeclaration) || !got.Tools[0].InputScoped || !strings.Contains(got.Tools[4].Description, "40") {
			t.Fatalf("lost positional, async or editor metadata: %+v, %+v", pos, got.Tools)
		}
		call, result := messages[1].Content[0].ToolCall, messages[2].Content[0].ToolResult
		if call.Kind != "" || call.ID != "id" || call.Arguments != input[1].Content[0].ToolCall.Arguments || result.ID != call.ID || result.Kind != "" || result.Status != provider.ToolResultFailed || result.Parts[len(result.Parts)-1].Text != "denied" || (len(result.Parts) == 2) != a.FunctionErrorsAsText {
			t.Fatalf("incorrect replay: %+v, %+v", call, result)
		}
		if snapshot() != before {
			t.Fatal("adapter mutated the next attempt's input")
		}
	}
}

func TestOrdinaryFunctionErrorReplay(t *testing.T) {
	// The same text can describe success or failure. No error marker should
	// leak into the original history when a retry uses a different provider.
	result := func(id string, status provider.ToolResultStatus) provider.Content {
		return provider.ToolResultContent(provider.ToolResult{ID: id, Kind: provider.ToolKindFunction, Status: status, Parts: []provider.Part{{Text: "42"}}})
	}
	in := []provider.Message{{Role: provider.MessageRoleUser, Content: []provider.Content{
		result("failed", provider.ToolResultFailed), result("ok", provider.ToolResultCompleted),
	}}}
	for _, asText := range []bool{true, false, true} {
		out := (Adapter{FunctionErrorsAsText: asText}).FunctionHistory(in)
		failed, ok := out[0].Content[0].ToolResult, out[0].Content[1].ToolResult
		want := []provider.Part{{Text: "42"}}
		if asText {
			want = append([]provider.Part{{Text: "Tool execution failed.\n"}}, want...)
		}
		if failed.ID != "failed" || failed.Status != provider.ToolResultFailed || !slices.Equal(failed.Parts, want) {
			t.Fatalf("failure replay (asText=%t): %+v", asText, failed)
		}
		if len(ok.Parts) != 1 || ok.Parts[0].Text != "42" || len(in[0].Content[0].ToolResult.Parts) != 1 {
			t.Fatal("modified successful result or original history")
		}
	}
}
