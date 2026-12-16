package toolsearch

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func catalog() *provider.CompleteOptions {
	return &provider.CompleteOptions{MaxTokens: new(100), Tools: []provider.Tool{
		{Kind: provider.ToolKindToolSearch},
		{Name: "ready"},
		{Name: "crm", Tools: []provider.Tool{
			{Name: "read", Deferred: new(true), Async: new(true)},
			{Name: "write", Deferred: new(true)},
		}},
	}}
}

func callChunk(id, name, args string) *provider.Completion {
	return &provider.Completion{Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: id, Name: name, Arguments: args}),
	}}}
}

func TestDiscoveryStream(t *testing.T) {
	opts := catalog()
	requests := 0
	next := func(in []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			requests++
			switch requests {
			case 1:
				if len(opts.Tools) != 2 || opts.Tools[0].Name != "ready" || opts.Tools[1].Name != "search_tools" {
					t.Fatalf("initial tools: %v", opts.Tools)
				}
				first := callChunk("search", "search_tools", `{"query":`)
				first.ID = "first"
				first.Usage = &provider.Usage{InputTokens: 40, OutputTokens: 3}
				yield(first, nil)
				yield(callChunk("", "", `"crm_read","limit":1}`), nil)
				yield(&provider.Completion{Output: callChunk("search", "search_tools", `{"query":"crm_read","limit":1}`).Message.Content, Status: provider.CompletionStatusCompleted, StopReason: provider.StopReasonToolUse, Usage: &provider.Usage{InputTokens: 40, OutputTokens: 10, ReasoningTokens: new(2)}}, nil)
			case 2:
				if *opts.MaxTokens != 90 || len(in) != 3 || in[1].Content[0].ToolCall.Name != "search_tools" || in[2].Content[0].ToolResult.ID != "search" {
					t.Fatalf("wrong continuation: %v, %v", in, opts)
				}
				if len(opts.Tools) != 3 || opts.Tools[1].Name != "crm" || len(opts.Tools[1].Tools) != 1 || opts.Tools[1].Tools[0].Name != "read" || opts.Tools[1].Tools[0].Deferred != nil || !*opts.Tools[1].Tools[0].Async {
					t.Fatalf("wrong partial namespace: %v", opts.Tools)
				}
				last := callChunk("call", "read", "{}")
				last.ID = "second"
				last.Message.Content[0].ToolCall.Namespace = "crm"
				last.Output = last.Message.Content
				last.Status = provider.CompletionStatusCompleted
				last.StopReason = provider.StopReasonToolUse
				last.Usage = &provider.Usage{InputTokens: 80, OutputTokens: 7, ReasoningTokens: new(3)}
				yield(last, nil)
			default:
				t.Fatal("executed a caller-owned tool")
			}
		}
	}
	var acc provider.CompletionAccumulator
	finishes := 0
	for c, err := range Complete(t.Context(), []provider.Message{provider.UserMessage("read")}, opts, next) {
		if err != nil {
			t.Fatal(err)
		}
		if c.ID != "first" {
			t.Fatalf("changed response ID: %s", c.ID)
		}
		if c.Status != "" || c.StopReason != "" || c.Output != nil {
			finishes++
		}
		if err := acc.AddStream(*c); err != nil {
			t.Fatal(err)
		}
	}
	res := acc.Result()
	if requests != 2 || finishes != 1 || res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 17 || *res.Usage.ReasoningTokens != 5 || *opts.MaxTokens != 100 {
		t.Fatalf("incorrect boundaries or usage: %+v %+v", res, res.Usage)
	}
	content := res.Message.Content
	if len(content) != 3 || content[0].ToolCall.Execution != "server" || content[1].ToolResult.ID != "search" || content[2].ToolCall.Name != "read" || strings.Contains(string(content[1].ToolResult.Payload), "write") {
		t.Fatalf("wrong final snapshot: %v", content)
	}
	if opts.Tools[2].Tools[0].Deferred == nil {
		t.Fatal("mutated catalog")
	}
}

func TestDiscoveryStops(t *testing.T) {
	for _, test := range []string{"limit", "incomplete", "max_tokens", "mixed", "cancel", "consumer", "error"} {
		t.Run(test, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			requests := 0
			want := errors.New("upstream error")
			next := func(_ []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
				return func(yield func(*provider.Completion, error) bool) {
					requests++
					if requests > maxSearches+1 {
						t.Fatal("unbounded inference")
					}
					if !slices.ContainsFunc(opts.Tools, func(t provider.Tool) bool { return t.Name == "search_tools" }) {
						message := provider.AssistantMessage("finished")
						yield(&provider.Completion{Message: &message, StopReason: provider.StopReasonEndTurn}, nil)
						return
					}
					chunk := callChunk(fmt.Sprint(requests), "search_tools", `{"query":"missing"}`)
					switch test {
					case "incomplete":
						chunk.Status = provider.CompletionStatusIncomplete
					case "max_tokens":
						chunk.Usage = &provider.Usage{OutputTokens: 100}
					case "mixed":
						chunk.Message.Content = append(chunk.Message.Content, provider.ToolCallContent(provider.ToolCall{ID: "external", Name: "ready", Arguments: "{}"}))
					case "cancel":
						cancel()
					case "error":
						yield(nil, want)
						return
					}
					yield(chunk, nil)
				}
			}
			var acc provider.CompletionAccumulator
			var failure error
			for chunk, err := range Complete(ctx, nil, catalog(), next) {
				if err != nil {
					failure = err
					break
				}
				acc.Add(*chunk)
				if test == "consumer" {
					break
				}
			}
			if test == "limit" {
				if requests != maxSearches+1 || acc.Result().Message.Text() != "finished" {
					t.Fatalf("loop did not terminate correctly: %d", requests)
				}
			} else if requests != 1 {
				t.Fatalf("unexpected extra inference: %d", requests)
			}
			switch test {
			case "error":
				if !errors.Is(failure, want) {
					t.Fatal(failure)
				}
			case "cancel":
				if !errors.Is(failure, context.Canceled) {
					t.Fatal(failure)
				}
			case "incomplete":
				if _, found := acc.Result().Message.ToolResult(); found {
					t.Fatal("executed unfinished search")
				}
			case "max_tokens":
				if acc.Result().StopReason != provider.StopReasonMaxTokens {
					t.Fatal("lost token limit")
				}
			case "mixed":
				if len(acc.Result().Message.ToolCalls()) != 2 {
					t.Fatal("lost application call")
				}
			}
		})
	}
}

func TestReplayAndCollisions(t *testing.T) {
	opts := catalog()
	opts.Tools = append(opts.Tools, provider.Tool{Name: "search_tools"}, provider.Tool{Name: "tool_search"}, provider.Tool{Kind: provider.ToolKindToolSearch, Execution: "client"})
	s := newSession(nil, opts)
	id := "wmts_" + base64.RawURLEncoding.EncodeToString([]byte(`{"ID":"old","Call":"opaque","Result":"opaque"}`))
	in := s.history([]provider.Message{{Role: provider.MessageRoleAssistant, Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: id, Kind: provider.ToolKindToolSearch}),
		provider.ToolResultContent(provider.ToolResult{ID: id, Kind: provider.ToolKindToolSearch, Payload: []byte(`[{"type":"function","name":"crm_write"}]`)}),
	}}})
	request := s.request(true)
	if !s.active || s.client == "tool_search" || s.hosted == "search_tools" || in[0].Content[0].ToolCall.ID != "old" || in[1].Content[0].ToolResult.ID != "old" || in[0].Content[0].ToolCall.Name != s.hosted {
		t.Fatal("helper collision or legacy signature leak")
	}
	if len(request.Tools[1].Tools) != 1 || request.Tools[1].Tools[0].Name != "write" {
		t.Fatal("lost flattened reference")
	}
	opts.ToolOptions = &provider.ToolOptions{Choice: provider.ToolChoiceAny, Allowed: []string{"crm_read"}}
	s = newSession(nil, opts)
	narrowed := s.request(true)
	if s.active || narrowed.Tools[1].Tools[0].Name != "read" {
		t.Fatal("tool choice did not override deferral")
	}
}

func TestDefaultNamespaceCollisions(t *testing.T) {
	for _, whole := range []bool{false, true} {
		opts := catalog()
		opts.Tools[2] = provider.Tool{Name: "functions", Deferred: new(whole), Tools: []provider.Tool{
			{Name: "ready", Deferred: new(true)},
			{Name: "search_tools", Deferred: new(true)},
			{Name: "tool_search", Deferred: new(true)},
		}}
		s := newSession(nil, opts)
		s.request(true)
		if s.hosted == "search_tools" || s.client == "tool_search" {
			t.Fatal("helper shadows a member of the default namespace")
		}
		if err := s.restore(&provider.ToolCall{Name: "ready"}); err != nil {
			t.Fatalf("hidden member blocked an available top-level function: %v", err)
		}
		for _, call := range []provider.ToolCall{
			{Name: "ready", Namespace: "functions"},
			{Name: "functions_ready"},
			{Name: "search_tools"},
			{Name: "tool_search"},
		} {
			if s.restore(&call) == nil {
				t.Fatalf("missed undiscovered member: %+v", call)
			}
		}
	}
}

func TestUndiscoveredCallIsNeverDispatched(t *testing.T) {
	for _, mode := range []string{"hosted", "client", "custom", "implicit namespace"} {
		t.Run(mode, func(t *testing.T) {
			opts := catalog()
			switch mode {
			case "client":
				opts.Tools[0].Execution = "client"
			case "custom":
				opts.Tools[0] = provider.Tool{Name: "find"}
			case "implicit namespace":
				opts.Tools[2].Name = "functions"
			}
			for _, snapshot := range []bool{false, true} {
				next := func([]provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
					return func(yield func(*provider.Completion, error) bool) {
						c := callChunk("c", "read", "{}")
						if mode != "implicit namespace" {
							c.Message.Content[0].ToolCall.Namespace = "crm"
						}
						if snapshot {
							c.Output, c.Message = c.Message.Content, nil
						}
						yield(c, nil)
					}
				}
				var rejected bool
				for delta, err := range Complete(t.Context(), nil, opts, next) {
					if delta != nil && (delta.Message != nil || delta.Output != nil) {
						t.Fatal("exposed an undiscovered function")
					}
					rejected = err != nil
				}
				if !rejected {
					t.Fatal("accepted undiscovered tool")
				}
			}
		})
	}
}

// Searches past the limit fail without running, so the model can still
// answer. Twice the limit ends the attempt.
func TestParallelSearch(t *testing.T) {
	for _, n := range []int{2, maxSearches + 1, 2*maxSearches + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			opts := catalog()
			opts.ToolDecider = decideFunc(func(context.Context, *provider.DecisionInput) (*provider.Decision, error) {
				t.Fatal("exact and over-limit searches should not invoke the decider")
				return nil, nil
			})
			rounds := 0
			next := func(in []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
				return func(yield func(*provider.Completion, error) bool) {
					rounds++
					if rounds == 1 {
						for i := range n {
							query := []string{"crm_read", "crm_write"}[i%2]
							if !yield(callChunk(fmt.Sprint(i), "search_tools", fmt.Sprintf(`{"query":%q}`, query)), nil) {
								return
							}
						}
						return
					}
					if len(in) != 2 || in[0].Role != provider.MessageRoleAssistant || in[1].Role != provider.MessageRoleUser || len(in[0].Content) != n || len(in[1].Content) != n {
						t.Fatalf("expected one call turn and one result turn, got %+v", in)
					}
					for i, p := range in[1].Content {
						if p.ToolResult == nil || p.ToolResult.ID != in[0].Content[i].ToolCall.ID {
							t.Fatal("unpaired search result")
						}
						if limited := i >= maxSearches; limited != (p.ToolResult.Status == provider.ToolResultFailed) || limited && !strings.Contains(p.ToolResult.Parts[0].Text, "limit") {
							t.Fatalf("result %d: %+v", i, p.ToolResult)
						}
					}
					if len(opts.Tools) != 2 || len(opts.Tools[1].Tools) != 2 {
						t.Fatalf("unexpected tools: %+v", opts.Tools)
					}
					m := provider.AssistantMessage("done")
					yield(&provider.Completion{Message: &m}, nil)
				}
			}
			var results []provider.ToolResult
			var err error
			for chunk, e := range Complete(t.Context(), nil, opts, next) {
				if err = e; chunk != nil && chunk.Message != nil {
					for _, p := range chunk.Message.Content {
						if p.ToolResult != nil {
							results = append(results, *p.ToolResult)
						}
					}
				}
			}
			if n > 2*maxSearches {
				if rounds != 1 || err == nil {
					t.Fatalf("rounds=%d, err=%v", rounds, err)
				}
				return
			}
			if rounds != 2 || err != nil || len(results) != n {
				t.Fatalf("rounds=%d, results=%d, err=%v", rounds, len(results), err)
			}
			if n > maxSearches && !strings.Contains(string(results[maxSearches].Payload), `"too_many_requests"`) {
				t.Fatalf("wrong limit result: %s", results[maxSearches].Payload)
			}
		})
	}
}

func TestHostedFunctionContinuation(t *testing.T) {
	var rounds, runs int
	opts := &provider.CompleteOptions{Tools: []provider.Tool{{Name: "retrieve"}, {Name: "private"}}, ToolOptions: &provider.ToolOptions{Choice: provider.ToolChoiceAny, Allowed: []string{"retrieve"}}, HostedTools: map[string]provider.HostedTool{
		"retrieve": func(_ context.Context, c provider.ToolCall, prior []provider.Content) (provider.ToolResult, error) {
			if c.Arguments != `{"q":"test"}` {
				t.Fatalf("lost streamed arguments: %s", c.Arguments)
			}
			runs++
			return provider.ToolResult{Parts: []provider.Part{{Text: "evidence"}}}, nil
		},
	}}
	next := func(messages []provider.Message, request *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			rounds++
			if request.HostedTools != nil {
				t.Fatal("leaked callbacks")
			}
			if rounds == maxSearches+1 {
				if request.ToolOptions.Choice != provider.ToolChoiceNone || len(request.Tools) != 1 || request.Tools[0].Name != "private" {
					t.Fatal("hosted call budget did not disable the function")
				}
				yield(&provider.Completion{Message: new(provider.AssistantMessage("done"))}, nil)
				return
			}
			if rounds > 1 {
				if request.ToolOptions.Choice != provider.ToolChoiceAuto || !slices.Equal(request.ToolOptions.Allowed, []string{"retrieve"}) {
					t.Fatalf("lost tool restrictions: %+v", request.ToolOptions)
				}
				result := messages[len(messages)-1].Content[0].ToolResult
				if result == nil || result.ID != fmt.Sprint(rounds-1) || result.Parts[0].Text != "evidence" {
					t.Fatal("missing result")
				}
			}
			yield(callChunk(fmt.Sprint(rounds), "retrieve", `{"q":`), nil)
			yield(callChunk("", "", `"test"}`), nil)
		}
	}
	delivered := 0
	for chunk, err := range Complete(t.Context(), nil, opts, next) {
		if err != nil {
			t.Fatal(err)
		}
		if chunk.Message == nil {
			continue
		}
		for _, p := range chunk.Message.Content {
			if p.ToolCall != nil {
				t.Fatal("leaked private argument fragments")
			}
			if p.ToolResult != nil {
				delivered++
			}
		}
	}
	if delivered != maxSearches || runs != maxSearches || rounds != maxSearches+1 || opts.ToolOptions.Choice != provider.ToolChoiceAny {
		t.Fatalf("results=%d runs=%d rounds=%d", delivered, runs, rounds)
	}
}
