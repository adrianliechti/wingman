package toolsearch

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"iter"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// Bound both inference rounds and optional decisions, including parallel calls.
const maxSearches = 4

// A continuation needs room for an answer. OpenAI rejects a lower output limit.
const minRoundTokens = 16

// Next runs one inference with ordinary declarations.
type Next func([]provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error]

// Complete runs discovery and explicitly registered hosted functions before
// the per-provider adapter. Application functions remain caller-owned.
func Complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions, next Next) iter.Seq2[*provider.Completion, error] {
	if options == nil {
		options = &provider.CompleteOptions{}
	}
	if len(options.HostedTools) == 0 && !slices.ContainsFunc(options.Tools, needsInline) && !hasSearchHistory(messages) {
		return next(messages, options)
	}
	return func(yield func(*provider.Completion, error) bool) {
		s := newSession(messages, options)
		input := s.history(provider.ResolveInstructions(messages))
		var previous []provider.Content
		var usage *provider.Usage
		var id string
		var snapshot bool
		searches := 0
		for {
			if ctx.Err() != nil {
				yield(nil, ctx.Err())
				return
			}
			opts := s.request(searches < maxSearches)
			if usage != nil && opts.MaxTokens != nil {
				opts.MaxTokens = new(*opts.MaxTokens - usage.OutputTokens)
			}
			if searches > 0 && len(options.HostedTools) > 0 && opts.ToolOptions != nil {
				// A required hosted call has now been made. Keep the original
				// allowlist in force while allowing a final text response.
				choice := *opts.ToolOptions
				if choice.Choice == provider.ToolChoiceAny {
					choice.Choice = provider.ToolChoiceAuto
				}
				if searches >= maxSearches && len(choice.Allowed) > 0 {
					choice.Allowed = slices.DeleteFunc(slices.Clone(choice.Allowed), func(name string) bool { return options.HostedTools[name] != nil })
					if len(choice.Allowed) == 0 {
						choice.Choice = provider.ToolChoiceNone
					}
				}
				opts.ToolOptions = &choice
			}
			if len(opts.Tools) == 0 {
				// Every function is still deferred, so no choice can apply.
				opts.ToolOptions = nil
			}
			passthrough := !s.active && !s.searched && searches == 0 && len(options.HostedTools) == 0
			var hidden hiddenCalls
			var acc provider.CompletionAccumulator
			for chunk, err := range next(input, opts) {
				if err != nil {
					yield(nil, err)
					return
				}
				if chunk == nil {
					continue
				}
				chunk, err = chunk.MapToolCalls(s.restore)
				if err != nil {
					yield(nil, err)
					return
				}
				if passthrough {
					if !yield(chunk, nil) {
						return
					}
					continue
				}
				acc.Add(*chunk)
				if id == "" {
					id = chunk.ID
				}
				snapshot = snapshot || chunk.Output != nil
				// Preserve live text, reasoning and argument fragments. There is
				// one public response ID and only the last round can finish it.
				delta := &provider.Completion{
					ID: id, Model: chunk.Model, Tier: chunk.Tier,
					Reasoning: chunk.Reasoning, ReasoningSnapshots: chunk.ReasoningSnapshots,
					Usage: sum(usage, chunk.Usage),
				}
				if searches == 0 {
					delta.InputTransformations = chunk.InputTransformations
				}
				delta.Message = chunk.Message
				if len(options.HostedTools) > 0 {
					delta.Message = hidden.visible(delta.Message)
				}
				if !yield(delta, nil) {
					return
				}
			}
			if passthrough {
				return
			}
			if ctx.Err() != nil {
				yield(nil, ctx.Err())
				return
			}
			done := acc.Result()
			usage = sum(usage, done.Usage)
			results, err := s.results(ctx, done, maxSearches-searches, previous)
			if err != nil {
				yield(nil, err)
				return
			}
			for _, p := range done.Message.Content {
				if p.ToolCall == nil || p.ToolCall.Kind != provider.ToolKindHosted {
					previous = append(previous, p)
				}
			}
			searches += len(results)
			if len(results) > 0 {
				previous = append(previous, results...)
				if !yield(&provider.Completion{ID: id, Model: done.Model, Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: results}}, nil) {
					return
				}
			}
			if len(results) > 0 && !done.Message.HasCallerToolCalls() {
				if usage == nil || opts.MaxTokens == nil || *options.MaxTokens-usage.OutputTokens >= minRoundTokens {
					// Continue exactly as if the caller replayed the same search pair.
					turn := provider.Message{Role: provider.MessageRoleAssistant, Content: slices.Concat(done.Message.Content, results)}
					input = append(input, s.history([]provider.Message{turn})...)
					continue
				}
				done.Status, done.StopReason = provider.CompletionStatusIncomplete, provider.StopReasonMaxTokens
			}
			done.ID, done.Message, done.Usage = id, nil, usage
			if searches != 0 {
				done.InputTransformations = nil
			}
			if snapshot {
				done.Output = previous
			}
			yield(done, nil)
			return
		}
	}
}

// Check the entire batch before executing any hosted function. Calls past
// the budget fail, so the model can still answer. A model that keeps calling
// ends the attempt.
func (s *session) results(ctx context.Context, done *provider.Completion, remaining int, previous []provider.Content) ([]provider.Content, error) {
	if done.Status != "" && done.Status != provider.CompletionStatusCompleted || done.StopReason == provider.StopReasonMaxTokens {
		return nil, nil
	}
	var calls []*provider.ToolCall
	for _, p := range done.Message.Content {
		if p.ToolCall != nil && (p.ToolCall.IsHostedSearch() || p.ToolCall.Kind == provider.ToolKindHosted) {
			calls = append(calls, p.ToolCall)
		}
	}
	if len(calls) > remaining+maxSearches {
		return nil, provider.InvalidResponse("too many tool searches")
	}
	for _, call := range calls {
		if done.ToolStatuses[call.ID] == provider.CompletionStatusIncomplete {
			return nil, provider.InvalidResponse("incomplete hosted tool call in completed response")
		}
		if call.IsHostedSearch() && !jsontext.Value(call.Arguments).IsValid() {
			return nil, provider.InvalidResponse("invalid tool search arguments")
		}
		if call.Kind == provider.ToolKindHosted && (s.options.HostedTools[call.Name] == nil || call.ID == "" || call.Namespace != "") {
			return nil, provider.InvalidResponse("invalid hosted tool call")
		}
	}
	var results []provider.Content
	for i, call := range calls {
		var result provider.ToolResult
		var err error
		switch {
		case i >= remaining:
			result = limited(*call)
		case call.Kind == provider.ToolKindHosted:
			run := s.options.HostedTools[call.Name]
			result, err = run(ctx, *call, slices.Concat(previous, results))
			result.Kind, result.Name, result.ID = provider.ToolKindHosted, call.Name, call.ID
		case s.variant == "":
			result = failed(call.ID, "unavailable", "Tool search is unavailable.")
		default:
			result, err = s.run(ctx, *call)
		}
		if err != nil {
			return nil, err
		}
		results = append(results, provider.ToolResultContent(result))
	}
	return results, nil
}

// Check every provider call, even when the client handles discovery itself.
func (s *session) restore(call *provider.ToolCall) error {
	if call.Name == "" {
		return nil
	}
	name := provider.FlattenToolName(*call)
	if group, ok := s.declared[call.Namespace]; ok && len(group.tool.Tools) > 0 {
		name = group.name
	}
	if e, ok := s.declared[name]; ok && searchable(*e.tool) && !s.loaded[name] {
		return provider.InvalidResponse("upstream called a deferred tool before discovery")
	}
	if call.Kind != provider.ToolKindFunction || call.Namespace != "" {
		return nil
	}
	if s.options.HostedTools[call.Name] != nil {
		if _, ok := s.declared[call.Name]; !ok {
			return provider.InvalidResponse("undeclared hosted tool")
		}
		call.Kind = provider.ToolKindHosted
		return nil
	}
	switch call.Name {
	case s.client:
		if s.hasClient {
			call.Kind, call.Execution, call.Name = provider.ToolKindToolSearch, "client", Name
		}
	case s.hosted:
		// Bedrock declares every function in the history, so a model can call
		// the helper after it was dropped. results answers such a call.
		if !s.active && !s.searched {
			return provider.InvalidResponse("upstream called tool search after it was disabled")
		}
		call.Kind, call.Execution, call.Name = provider.ToolKindToolSearch, "server", cmp.Or(s.variant, Name)
	}
	return nil
}

func (s *session) run(ctx context.Context, call provider.ToolCall) (provider.ToolResult, error) {
	if s.index == nil {
		s.index = buildIndex(s.options.Tools)
	}
	names, err := s.index.search(ctx, call.Arguments, s.variant == "tool_search_tool_regex", s.options.ToolDecider)
	if ctx.Err() != nil {
		return provider.ToolResult{}, ctx.Err()
	}
	if errors.Is(err, provider.ErrRejected) {
		return provider.ToolResult{}, err
	}
	if err != nil {
		return failed(call.ID, "invalid_tool_input", err.Error()), nil
	}
	payload, err := s.payload(names)
	return Result(call.ID, "server", "completed", payload), err
}

// Provider deltas report cumulative usage within a round. Add only the
// completed rounds to each snapshot; Merge alone would lose billable tokens.
func sum(prev, cur *provider.Usage) *provider.Usage {
	if prev == nil {
		return cur
	}
	if cur == nil {
		return prev
	}
	total := *cur
	total.InputTokens += prev.InputTokens
	total.OutputTokens += prev.OutputTokens
	total.CacheReadInputTokens += prev.CacheReadInputTokens
	total.CacheCreationInputTokens += prev.CacheCreationInputTokens
	if prev.ReasoningTokens != nil {
		n := *prev.ReasoningTokens
		if cur.ReasoningTokens != nil {
			n += *cur.ReasoningTokens
		}
		total.ReasoningTokens = &n
	}
	if prev.CacheWriteTokensDetails != nil {
		d := *prev.CacheWriteTokensDetails
		if c := cur.CacheWriteTokensDetails; c != nil {
			d.StandardTokens += c.StandardTokens
			d.ExtendedTokens += c.ExtendedTokens
		}
		total.CacheWriteTokensDetails = &d
	}
	return &total
}

// A hosted request is private until its result is available. Fragments
// without a name still belong to their original call, even if interleaved.
type hiddenCalls struct {
	ids  map[string]bool
	last string
}

func (h *hiddenCalls) visible(m *provider.Message) *provider.Message {
	if m == nil {
		return nil
	}
	var visible []provider.Content
	for i, p := range m.Content {
		if call := p.ToolCall; call != nil {
			if call.ID != "" {
				h.last = call.ID
			}
			if call.Kind == provider.ToolKindHosted {
				if h.ids == nil {
					h.ids = map[string]bool{}
				}
				h.ids[h.last] = true
			}
			if h.ids[h.last] {
				if visible == nil {
					visible = append(make([]provider.Content, 0, len(m.Content)), m.Content[:i]...)
				}
				continue
			}
		}
		if visible != nil {
			visible = append(visible, p)
		}
	}
	if visible == nil {
		return m
	}
	if len(visible) == 0 {
		return nil
	}
	copy := *m
	copy.Content = visible
	return &copy
}

// limited answers a call past the budget without running it. Hosted results
// use the web payload, which reports the error next to the query or URL.
func limited(call provider.ToolCall) provider.ToolResult {
	if call.Kind != provider.ToolKindHosted {
		return failed(call.ID, "too_many_requests", "The tool call limit for this response is reached. Answer with what you have.")
	}
	payload := map[string]any{}
	json.Unmarshal([]byte(call.Arguments), &payload)
	payload["error"] = "max_uses_exceeded"
	data, _ := json.Marshal(payload, json.Deterministic(true))
	return provider.ToolResult{ID: call.ID, Kind: provider.ToolKindHosted, Name: call.Name, Status: provider.ToolResultFailed, Payload: data, Parts: []provider.Part{{Text: string(data)}}}
}
