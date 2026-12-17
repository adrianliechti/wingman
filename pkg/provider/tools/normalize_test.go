package tools

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"iter"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/computeruse"
)

func TestNormalizeClientCalls(t *testing.T) {
	anthropic := provider.Tool{Kind: provider.ToolKindComputer, Name: computeruse.Name, Dialect: computeruse.DialectAnthropic, Display: &provider.Display{Width: 8, Height: 8}}
	bash := provider.Tool{Kind: provider.ToolKindShell, Name: "bash"}
	for _, tc := range []struct {
		name   string
		tool   provider.Tool
		status provider.CompletionStatus
		chunks []string
		want   string
	}{
		{"key alias", anthropic, "", []string{`{"action":"key",`, `"key":"Return"}`}, `{"action":"key","text":"Return"}`},
		{"documented defaults", provider.Tool{Kind: provider.ToolKindComputer, Name: computeruse.Name, Dialect: computeruse.DialectOpenAI}, "",
			[]string{`{"actions":[{"type":"click","x":1,"y":2,"keys":null},{"type":"double_click","x":1,"y":2},{"type":"scroll","x":1,"y":2,"scroll_y":-3}]}`},
			`{"actions":[{"type":"click","button":"left","x":1,"y":2},{"type":"double_click","x":1,"y":2,"keys":[]},{"type":"scroll","x":1,"y":2,"scroll_x":0,"scroll_y":-3}]}`},
		{"null means absent", bash, "", []string{`{"command":"ls",`, `"restart":null}`}, `{"command":"ls"}`},
		{"unknown field left for validation", bash, "", []string{`{"command":"ls","description":"list"}`}, `{"command":"ls","description":"list"}`},
		{"truncated", anthropic, provider.CompletionStatusIncomplete, []string{`{"action":"ke`}, `{"action":"ke`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := func(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
				return func(yield func(*provider.Completion, error) bool) {
					for i, chunk := range tc.chunks {
						call := provider.ToolCall{ID: "call", Arguments: chunk}
						if i == 0 {
							call.Name = tc.tool.Name
						}
						if !yield(&provider.Completion{Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{provider.ToolCallContent(call)}}}, nil) {
							return
						}
					}
					yield(&provider.Completion{Status: tc.status}, nil)
				}
			}
			var got string
			for delta, err := range (Adapter{}).Complete(t.Context(), nil, &provider.CompleteOptions{Tools: []provider.Tool{tc.tool}}, next) {
				if err != nil {
					t.Fatal(err)
				}
				if delta.Message != nil {
					for _, c := range delta.Message.Content {
						got += c.ToolCall.Arguments
					}
				}
			}
			if got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestComputerScreenSize(t *testing.T) {
	var screenshot bytes.Buffer
	if err := png.Encode(&screenshot, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	history := []provider.Message{
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "c", Name: computeruse.Name, Kind: provider.ToolKindComputer, Arguments: `{"actions":[{"type":"screenshot"}]}`})}},
		{Role: provider.MessageRoleUser, Content: []provider.Content{provider.ToolResultContent(provider.ToolResult{ID: "c", Kind: provider.ToolKindComputer, Parts: []provider.Part{{File: &provider.File{Content: screenshot.Bytes(), ContentType: "image/png"}}}})}},
	}
	options := &provider.CompleteOptions{Tools: []provider.Tool{{Kind: provider.ToolKindComputer, Name: computeruse.Name, Dialect: computeruse.DialectOpenAI}}}
	for _, tc := range []struct {
		messages []provider.Message
		sized    bool
	}{{history, true}, {nil, false}} {
		_, got, _, err := (Adapter{}).prepare(tc.messages, options)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got.Tools[0].Description, "The screen size is 3x2 pixels.") != tc.sized || options.Tools[0].Display != nil {
			t.Fatalf("description %q, declaration %+v", got.Tools[0].Description, options.Tools[0])
		}
	}
}

// Clients replay shell_call actions with null limits, as the API documents
// them. A model that sees those nulls answers with the string "null".
func TestShellHistoryOmitsNulls(t *testing.T) {
	history := []provider.Message{{Role: provider.MessageRoleAssistant, Content: []provider.Content{provider.ToolCallContent(provider.ToolCall{
		ID: "c", Name: "shell", Kind: provider.ToolKindShell, Arguments: `{"commands":["pwd"],"timeout_ms":null,"max_output_length":null}`,
	})}}}
	options := &provider.CompleteOptions{Tools: []provider.Tool{{Kind: provider.ToolKindShell, Name: "shell"}}}
	messages, _, _, err := (Adapter{}).prepare(history, options)
	if err != nil {
		t.Fatal(err)
	}
	if got := messages[0].Content[0].ToolCall.Arguments; got != `{"commands":["pwd"]}` {
		t.Fatalf("replayed %s", got)
	}
}
