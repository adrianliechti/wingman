package tools

import (
	"encoding/json/jsontext"
	"iter"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/computeruse"
	"github.com/adrianliechti/wingman/pkg/provider/tools/shell"
)

// normalizeCalls repairs computer and shell calls with their Normalize
// functions. Hold each call until its JSON object is complete, then rewrite
// it. Arguments that cannot be repaired pass unchanged, so the protocol layer
// reports the error.
func normalizeCalls(tools []provider.Tool, stream iter.Seq2[*provider.Completion, error]) iter.Seq2[*provider.Completion, error] {
	rewrites := make(map[string]func(string) string)
	for _, t := range tools {
		switch {
		case t.Kind == provider.ToolKindComputer && len(t.Tools) == 0:
			rewrites[computeruse.Name] = func(args string) string { return computeruse.Normalize(t.Dialect, args) }
		case t.Kind == provider.ToolKindShell:
			rewrites[t.Name] = func(args string) string { return shell.Normalize(t.Name, args) }
		}
	}
	if len(rewrites) == 0 {
		return stream
	}
	rewrite := func(c *provider.ToolCall) func(string) string {
		if c.Namespace != "" {
			return nil
		}
		return rewrites[c.Name]
	}
	type call struct {
		strings.Builder
		rewrite func(string) string
		done    bool
	}
	return func(yield func(*provider.Completion, error) bool) {
		calls := make(map[string]*call)
		var order []string
		var status provider.CompletionStatus
		var recovered []provider.Content
		fragment := func(c *provider.ToolCall) error {
			state := calls[c.ID]
			if state == nil {
				fn := rewrite(c)
				if fn == nil {
					return nil
				}
				state = &call{rewrite: fn}
				calls[c.ID] = state
				order = append(order, c.ID)
			}
			if c.Arguments == "" {
				return nil
			}
			if state.done {
				if strings.TrimSpace(c.Arguments) != "" {
					return provider.InvalidResponse("unexpected arguments after a complete tool call")
				}
				c.Arguments = ""
				return nil
			}
			state.WriteString(c.Arguments)
			c.Arguments = ""
			if raw := strings.TrimSpace(state.String()); strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") && jsontext.Value(raw).IsValid() {
				c.Arguments, state.done = state.rewrite(raw), true
				state.Reset()
			}
			return nil
		}
		snapshot := func(c *provider.ToolCall) error {
			fn := rewrite(c)
			if fn == nil {
				return nil
			}
			c.Arguments = fn(c.Arguments)
			// A snapshot can complete a call whose fragments are still held.
			if state := calls[c.ID]; state != nil && !state.done {
				recovered = append(recovered, provider.ToolCallContent(provider.ToolCall{ID: c.ID, Arguments: c.Arguments}))
				state.done = true
				state.Reset()
			}
			return nil
		}
		flush := func() bool {
			if len(recovered) == 0 {
				return true
			}
			message := &provider.Message{Role: provider.MessageRoleAssistant, Content: recovered}
			recovered = nil
			return yield(&provider.Completion{Message: message}, nil)
		}
		for delta, err := range stream {
			if err != nil {
				yield(nil, err)
				return
			}
			if delta == nil {
				continue
			}
			if delta.Status != "" {
				status = delta.Status
			}
			delta, err = delta.MapToolCallParts(fragment, snapshot)
			if err != nil {
				yield(nil, err)
				return
			}
			if !flush() || !yield(delta, nil) {
				return
			}
		}
		if status == provider.CompletionStatusFailed || status == provider.CompletionStatusRefused {
			return
		}
		// Truncated or unreadable arguments reach the protocol layer as they arrived.
		for _, id := range order {
			if state := calls[id]; !state.done && state.Len() > 0 {
				recovered = append(recovered, provider.ToolCallContent(provider.ToolCall{ID: id, Arguments: state.String()}))
			}
		}
		flush()
	}
}
