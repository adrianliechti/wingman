package custom

import (
	"iter"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// Restore puts freeform text back on client calls. A model may split a
// JSON string at any byte, interleave calls or supply a final snapshot.
// Only the original declaration identifies a custom tool. An ordinary
// function can have exactly the same {"input": ...} shape.
func Restore(tools []provider.Tool, stream iter.Seq2[*provider.Completion, error]) iter.Seq2[*provider.Completion, error] {
	return restore(tools, stream, declaredInput)
}

// RestoreStrict requires an explicit input string. An empty object from a
// strict function is a malformed call, even when empty text would be valid.
func RestoreStrict(tools []provider.Tool, stream iter.Seq2[*provider.Completion, error]) iter.Seq2[*provider.Completion, error] {
	return restore(tools, stream, unwrap)
}

func restore(tools []provider.Tool, stream iter.Seq2[*provider.Completion, error], decode func(string) (string, bool)) iter.Seq2[*provider.Completion, error] {
	// Keep the namespace as part of the identity. A top-level files_edit
	// and an edit tool inside files can coexist on a namespace-aware API.
	type key struct{ namespace, name string }
	var names map[key]bool
	for _, t := range provider.FlattenTools(tools) {
		if t.Kind == provider.ToolKindCustom {
			if names == nil {
				names = make(map[key]bool)
			}
			names[key{t.Namespace, t.Name}] = true
		}
	}
	if len(names) == 0 {
		return stream
	}
	declared := func(c *provider.ToolCall) bool {
		return names[key{c.Namespace, provider.FlattenToolName(*c)}]
	}
	return func(yield func(*provider.Completion, error) bool) {
		calls := make(map[string]*arguments)
		var order []string
		fragment := func(c *provider.ToolCall) error {
			state := calls[c.ID]
			if state == nil {
				if !declared(c) {
					return nil
				}
				state = &arguments{}
				calls[c.ID] = state
				order = append(order, c.ID)
			}
			c.Kind = provider.ToolKindCustom
			if c.Arguments == "" {
				return nil
			}
			if state.done {
				if strings.TrimSpace(c.Arguments) != "" {
					return invalidInput()
				}
				c.Arguments = ""
				return nil
			}
			state.WriteString(c.Arguments)
			c.Arguments = ""
			if raw := strings.TrimSpace(state.String()); strings.HasSuffix(raw, "}") {
				if input, ok := decode(raw); ok {
					c.Arguments, state.done = input, true
					state.Reset()
				}
			}
			return nil
		}
		var status provider.CompletionStatus
		var toolStatuses map[string]provider.CompletionStatus
		// Recover partial text only for a cut-off call. A malformed earlier
		// wrapper must never become executable just because the turn ended early.
		truncated := func(id string) bool {
			if s := toolStatuses[id]; s != "" {
				return s == provider.CompletionStatusIncomplete
			}
			return status == provider.CompletionStatusIncomplete
		}
		var recovered []provider.Content
		recoverInput := func(id, text string) {
			call := provider.ToolCall{ID: id, Kind: provider.ToolKindCustom, Arguments: text}
			recovered = append(recovered, provider.ToolCallContent(call))
		}
		flush := func() bool {
			if len(recovered) == 0 {
				return true
			}
			message := &provider.Message{Role: provider.MessageRoleAssistant, Content: recovered}
			recovered = nil
			return yield(&provider.Completion{Message: message}, nil)
		}
		snapshot := func(c *provider.ToolCall) error {
			if !declared(c) {
				return nil
			}
			c.Kind = provider.ToolKindCustom
			input, ok := decode(c.Arguments)
			if !ok {
				if !truncated(c.ID) {
					return invalidInput()
				}
				input, _ = UnwrapPartial(c.Arguments)
			}
			c.Arguments = input
			// A snapshot can finish a wrapper whose fragments have yet
			// to yield any text. Keep the streamed item in sync.
			if state := calls[c.ID]; state != nil && !state.done {
				recoverInput(c.ID, input)
				state.done = true
				state.Reset()
			}
			return nil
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
			if delta.ToolStatuses != nil {
				toolStatuses = delta.ToolStatuses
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
		for _, id := range order {
			state := calls[id]
			if state.done {
				continue
			}
			if !truncated(id) {
				yield(nil, invalidInput())
				return
			}
			if text, ok := UnwrapPartial(state.String()); ok {
				recoverInput(id, text)
			}
		}
		flush()
	}
}

type arguments struct {
	strings.Builder
	done bool
}

func invalidInput() error {
	return provider.InvalidResponse("custom tool requires a single string input")
}
