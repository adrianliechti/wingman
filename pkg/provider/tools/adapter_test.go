package tools

import (
	"context"
	"encoding/json/v2"
	"iter"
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
	native, original, _, err := (Adapter{NativeSearch: true, Async: provider.AsyncByResult}).prepare(history, options)
	if err != nil || original.Tools[1].Kind != provider.ToolKindWait || native[1].Content[0].ToolResult.Status != provider.ToolResultRunning {
		t.Fatalf("native replay changed: %v", err)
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
	adapter := Adapter{NativeSearch: true}
	input, opts, names, err := adapter.prepare(history, options)
	if err != nil {
		t.Fatal(err)
	}
	got := input[0].Content[0].AdditionalTools
	if got.ID != addition.ID || got.Tools[0].Async != nil || opts.Tools[0].Async != nil || !names["lookup"] || addition.Tools[0].Async == nil {
		t.Fatal("positional declaration was lost, mutated or leaked async")
	}

	history = []provider.Message{{Role: provider.MessageRoleAssistant, Content: []provider.Content{
		provider.ToolResultContent(provider.ToolResult{Kind: provider.ToolKindToolSearch, Execution: "server",
			Payload: []byte(`[{"type":"function","name":"lookup","parameters":{"type":"object"},"async":true}]`)}),
	}}}
	input, opts, names, err = adapter.prepare(history, nil)
	if err != nil || len(input) != 0 || len(opts.Tools) != 1 || opts.Tools[0].Async != nil || !names["lookup"] {
		t.Fatalf("discovered async function was not adapted: %v, %v", opts, err)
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
