package toolsearch

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func collect(t *testing.T, messages []provider.Message, opts *provider.CompleteOptions, next Next) *provider.Completion {
	t.Helper()
	var acc provider.CompletionAccumulator
	for chunk, err := range Complete(t.Context(), messages, opts, next) {
		if err != nil {
			t.Fatal(err)
		}
		acc.Add(*chunk)
	}
	return acc.Result()
}

// Bedrock declares every function in the history again, including a dropped
// search helper. A call to it still gets an answer.
func TestSearchAfterHelperDropped(t *testing.T) {
	history := []provider.Message{
		provider.UserMessage("Use crm."),
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{
			provider.ToolCallContent(provider.ToolCall{ID: "s1", Kind: provider.ToolKindToolSearch}),
			provider.ToolResultContent(provider.ToolResult{ID: "s1", Kind: provider.ToolKindToolSearch, Payload: []byte(`[{"type":"function","name":"crm_read"},{"type":"function","name":"crm_write"}]`)}),
			provider.TextContent("Loaded."),
		}},
		provider.UserMessage("Search again."),
	}
	rounds := 0
	next := func(in []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			rounds++
			if slices.ContainsFunc(opts.Tools, func(t provider.Tool) bool { return t.Name == "search_tools" }) {
				t.Fatal("declared the helper with nothing pending")
			}
			if rounds == 1 {
				yield(callChunk("s2", "search_tools", `{"query":"crm_read"}`), nil)
				return
			}
			result := in[len(in)-1].Content[0].ToolResult
			if result == nil || result.ID != "s2" || !strings.Contains(result.Parts[0].Text, "crm_read") {
				t.Fatalf("unanswered search: %+v", in[len(in)-1])
			}
			yield(&provider.Completion{Message: new(provider.AssistantMessage("done"))}, nil)
		}
	}
	if done := collect(t, history, catalog(), next); rounds != 2 || done.Message.Text() != "done" {
		t.Fatalf("rounds=%d: %+v", rounds, done.Message)
	}
}

// A continuation needs room for an answer. OpenAI rejects fewer than 16
// output tokens.
func TestSearchLeavesTooFewTokens(t *testing.T) {
	for _, used := range []int{100 - minRoundTokens, 100 - minRoundTokens + 1} {
		t.Run(fmt.Sprint(used), func(t *testing.T) {
			rounds := 0
			next := func(_ []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
				return func(yield func(*provider.Completion, error) bool) {
					rounds++
					if rounds == 2 {
						if *opts.MaxTokens != minRoundTokens {
							t.Fatalf("max tokens %d", *opts.MaxTokens)
						}
						yield(&provider.Completion{Message: new(provider.AssistantMessage("done"))}, nil)
						return
					}
					chunk := callChunk("s1", "search_tools", `{"query":"crm_read"}`)
					chunk.Usage = &provider.Usage{OutputTokens: used}
					yield(chunk, nil)
				}
			}
			done := collect(t, nil, catalog(), next)
			if fits := used <= 100-minRoundTokens; fits && rounds != 2 || !fits && (rounds != 1 || done.StopReason != provider.StopReasonMaxTokens) {
				t.Fatalf("rounds=%d, stop=%s", rounds, done.StopReason)
			}
		})
	}
}

// When every function stays deferred, a forced choice has nothing to apply to.
func TestForcedChoiceWithoutTools(t *testing.T) {
	opts := &provider.CompleteOptions{
		Tools:       []provider.Tool{{Kind: provider.ToolKindToolSearch}, {Name: "hidden", Deferred: new(true)}},
		ToolOptions: &provider.ToolOptions{Choice: provider.ToolChoiceAny},
	}
	rounds := 0
	next := func(_ []provider.Message, request *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			rounds++
			if rounds <= maxSearches {
				if request.ToolOptions == nil || request.ToolOptions.Choice != provider.ToolChoiceAny {
					t.Fatal("lost the forced choice")
				}
				yield(callChunk(fmt.Sprint(rounds), "search_tools", `{"query":"absent"}`), nil)
				return
			}
			if len(request.Tools) != 0 || request.ToolOptions != nil {
				t.Fatalf("forced a choice without tools: %+v", request)
			}
			yield(&provider.Completion{Message: new(provider.AssistantMessage("done"))}, nil)
		}
	}
	if done := collect(t, nil, opts, next); rounds != maxSearches+1 || done.Message.Text() != "done" {
		t.Fatalf("rounds=%d", rounds)
	}
}

// Retrieval shares the budget. A call past it fails like an exhausted web
// tool and keeps its query.
func TestHostedCallPastLimit(t *testing.T) {
	runs := 0
	opts := &provider.CompleteOptions{Tools: []provider.Tool{{Name: "web_search"}}, HostedTools: map[string]provider.HostedTool{
		"web_search": func(context.Context, provider.ToolCall, []provider.Content) (provider.ToolResult, error) {
			runs++
			return provider.ToolResult{Payload: []byte(`{"query":"q"}`), Parts: []provider.Part{{Text: "evidence"}}}, nil
		},
	}}
	rounds := 0
	next := func([]provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			rounds++
			if rounds == 2 {
				yield(&provider.Completion{Message: new(provider.AssistantMessage("done"))}, nil)
				return
			}
			for i := range maxSearches + 1 {
				if !yield(callChunk(fmt.Sprint(i), "web_search", `{"query":"q"}`), nil) {
					return
				}
			}
		}
	}
	var results []provider.ToolResult
	for chunk, err := range Complete(t.Context(), nil, opts, next) {
		if err != nil {
			t.Fatal(err)
		}
		if chunk.Message != nil {
			for _, p := range chunk.Message.Content {
				if p.ToolResult != nil {
					results = append(results, *p.ToolResult)
				}
			}
		}
	}
	if runs != maxSearches || len(results) != maxSearches+1 {
		t.Fatalf("runs=%d results=%d", runs, len(results))
	}
	last := results[maxSearches]
	if last.Status != provider.ToolResultFailed || last.Kind != provider.ToolKindHosted || last.Name != "web_search" || string(last.Payload) != `{"error":"max_uses_exceeded","query":"q"}` {
		t.Fatalf("wrong limit result: %+v %s", last, last.Payload)
	}
}
