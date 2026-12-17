package adapter

import (
	"context"
	"iter"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestStrictAnswerAfterSearch(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		reject     bool
	}{
		{"valid", `{"ok":true}`, false},
		{"invalid", `{"ok":42}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := &provider.CompleteOptions{
				Tools: []provider.Tool{{Kind: provider.ToolKindToolSearch}, {Name: "lookup", Deferred: new(true)}},
				Schema: &provider.Schema{Strict: new(true), Properties: map[string]any{
					"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}, "required": []string{"ok"},
				}},
			}
			rounds := 0
			next := func(_ context.Context, _ []provider.Message, _ *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
				return func(yield func(*provider.Completion, error) bool) {
					rounds++
					m := provider.AssistantMessage(tc.text)
					if rounds == 1 {
						m.Content = []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "s", Name: "search_tools", Arguments: `{"query":"lookup"}`})}
					}
					yield(&provider.Completion{Message: &m, Status: provider.CompletionStatusCompleted}, nil)
				}
			}
			var got *provider.Completion
			var failure error
			for got, failure = range (Protocol{}).Complete(t.Context(), nil, opts, next) {
			}
			if rounds != 2 || got == nil || (failure != nil) != tc.reject || tc.reject && got.Message != nil || !tc.reject && got.Text() != tc.text {
				t.Fatalf("rounds=%d, completion=%+v, error=%v", rounds, got, failure)
			}
		})
	}
}
