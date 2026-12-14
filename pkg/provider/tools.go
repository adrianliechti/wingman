package provider

import (
	"fmt"
	"slices"
)

// AsyncToolSupport describes when a client can defer a tool result.
// Schema discovery (Tool.Deferred) is independent of execution.
type AsyncToolSupport uint8

const (
	NoAsyncTools       AsyncToolSupport = iota
	AsyncByDeclaration                  // blocking unless the declaration opts in
	AsyncByDefault                      // non-blocking unless the declaration opts out
	AsyncOnly                           // every function is non-blocking
	AsyncByResult                       // a running result and an explicit wait tool
)

// Configurable reports whether the upstream accepts an explicit choice per tool.
func (mode AsyncToolSupport) Configurable() bool {
	return mode == AsyncByDeclaration || mode == AsyncByDefault
}

// Validate checks declarations and replay after routing. A provider must never
// turn an intermediate result into the final output of a call.
func (mode AsyncToolSupport) Validate(tools []Tool, messages []Message) error {
	tools = FlattenTools(tools)
	allowAsync := mode.Configurable() || mode == AsyncOnly
	wait := false
	for _, tool := range tools {
		if tool.Kind == ToolKindWait {
			if mode != AsyncByResult {
				return UnsupportedToolError(tool)
			}
			if wait || tool.Name != "wait" || tool.Namespace != "" {
				return fmt.Errorf("expected one wait tool named wait")
			}
			if limit := tool.MaxWaitSeconds; limit != nil && (*limit < 1 || *limit > 86400) {
				return fmt.Errorf("wait.max_wait_seconds must be between 1 and 86400")
			}
			wait = true
		}
		if tool.Async == nil {
			continue
		}
		if *tool.Async && tool.Kind != ToolKindFunction && tool.Kind != ToolKindCustom {
			return fmt.Errorf("async is only supported for client functions and custom tools")
		}
		if !*tool.Async && mode == AsyncOnly {
			return fmt.Errorf("this model requires non-blocking tools, got async=false for %q", tool.Name)
		}
		if *tool.Async && !allowAsync {
			return fmt.Errorf("async tool declarations are unsupported for this model: %q", tool.Name)
		}
	}

	// Only declared client functions can stay open. This excludes wait
	// itself and built-in tools from progress reporting.
	var functions map[string]bool
	if wait {
		functions = make(map[string]bool)
		for _, tool := range tools {
			if tool.Kind != ToolKindFunction {
				continue
			}
			if tool.Name == "wait" {
				return fmt.Errorf("wait conflicts with the declared wait tool")
			}
			functions[tool.Name] = true
		}
	}
	return validateToolHistory(messages, allowAsync, functions)
}

func validateToolHistory(messages []Message, allowAsync bool, functions map[string]bool) error {
	// Messages merges consecutive user messages. Only an assistant turn
	// permits another result for a running call.
	type callState struct {
		turn             int
		answered, closed bool
	}
	calls := make(map[string]callState)
	turn := 0
	for _, message := range messages {
		if message.Role == MessageRoleAssistant {
			turn++
		}
		for i := range message.Content {
			part := &message.Content[i]
			if call := part.ToolCall; call != nil {
				if call.Async && !allowAsync {
					return fmt.Errorf("async tool call replay is unsupported for this model: %q", call.ID)
				}
				if functions != nil && message.Role == MessageRoleAssistant && call.Kind == ToolKindFunction && functions[FlattenToolName(*call)] {
					if _, exists := calls[call.ID]; exists || call.ID == "" {
						return fmt.Errorf("invalid or duplicate tool call ID %q", call.ID)
					}
					calls[call.ID] = callState{turn: turn}
				}
			}
			result := part.ToolResult
			if result == nil {
				continue
			}
			state, found := calls[result.ID]
			if result.Status == ToolResultRunning {
				if functions == nil {
					return fmt.Errorf("running tool result %q requires a supported wait tool", result.ID)
				}
				if !found || result.Kind != ToolKindFunction {
					return fmt.Errorf("running result %q requires an open client function call and its declaration", result.ID)
				}
			} else if result.Status != ToolResultCompleted && result.Status != ToolResultFailed {
				return fmt.Errorf("tool result %q has unknown status %d", result.ID, result.Status)
			}
			if !found {
				continue
			}
			if message.Role != MessageRoleUser || state.closed {
				return fmt.Errorf("unexpected result for tool call %q", result.ID)
			}
			if !state.answered && state.turn != turn {
				return fmt.Errorf("first result for tool call %q must follow the call", result.ID)
			}
			if state.answered && state.turn == turn {
				return fmt.Errorf("only one result per turn is allowed for tool call %q", result.ID)
			}
			// A tool reference must arrive in a single, final result.
			// A previous running result makes even a completed result late.
			if result.Status == ToolResultRunning || state.answered {
				for _, part := range result.Parts {
					if part.ToolReference != "" {
						return fmt.Errorf("running or late result for tool call %q cannot contain a tool_reference", result.ID)
					}
				}
			}
			calls[result.ID] = callState{turn: turn, answered: true, closed: result.Status != ToolResultRunning}
		}
	}
	return nil
}

// UnsupportedToolError reports a tool kind the targeted provider cannot host
// or emulate — silently dropping it would leave the model unable to call a
// tool the client believes exists.
func UnsupportedToolError(t Tool) error {
	name := t.Name

	if name == "" {
		name = string(t.Kind)
	}

	return &ProviderError{
		Kind:    ErrorKindInvalidArgument,
		Message: fmt.Sprintf("Tool '%s' of type '%s' is not supported by this provider.", name, t.Kind),
	}
}

// MapToolCalls applies the same conversion to streamed calls and the
// authoritative output snapshot. The upstream's data remains reusable.
func (c *Completion) MapToolCalls(visit func(*ToolCall) error) (*Completion, error) {
	return c.MapToolCallParts(visit, visit)
}

// MapToolCallParts lets a stream decoder treat complete snapshot calls
// independently from fragments with the same ID.
func (c *Completion) MapToolCallParts(delta, snapshot func(*ToolCall) error) (*Completion, error) {
	mapParts := func(parts []Content, visit func(*ToolCall) error) ([]Content, error) {
		var changed []Content
		for i, part := range parts {
			if part.ToolCall == nil {
				continue
			}
			call := *part.ToolCall
			if err := visit(&call); err != nil {
				return nil, err
			}
			if call != *part.ToolCall {
				if changed == nil {
					changed = slices.Clone(parts)
				}
				changed[i].ToolCall = &call
			}
		}
		return changed, nil
	}
	if c.Message != nil {
		parts, err := mapParts(c.Message.Content, delta)
		if err != nil {
			return nil, err
		}
		if parts != nil {
			c = new(*c)
			c.Message = new(*c.Message)
			c.Message.Content = parts
		}
	}
	parts, err := mapParts(c.Output, snapshot)
	if err != nil {
		return nil, err
	}
	if parts != nil {
		c = new(*c)
		c.Output = parts
	}
	return c, nil
}

func FlattenTools(tools []Tool) []Tool {
	if !hasNested(tools) {
		return tools
	}

	out := make([]Tool, 0, len(tools))
	for _, t := range tools {
		if len(t.Tools) == 0 {
			out = append(out, t)
			continue
		}
		for _, child := range t.Tools {
			flat := child
			flat.Name = flattenedToolName(t.Name, child.Name)
			flat.Namespace = t.Name
			flat.Tools = nil
			out = append(out, flat)
		}
	}
	return out
}

func ToolAliases(tools []Tool) map[string]Tool {
	result := map[string]Tool{}

	for _, t := range tools {
		for _, child := range t.Tools {
			result[flattenedToolName(t.Name, child.Name)] = Tool{Name: child.Name, Namespace: t.Name}
		}
	}

	return result
}

func UnflattenToolCall(aliases map[string]Tool, call ToolCall) ToolCall {
	if alias, ok := aliases[call.Name]; ok {
		call.Name = alias.Name
		call.Namespace = alias.Namespace
	}

	return call
}

func FlattenToolName(call ToolCall) string {
	if call.Namespace != "" && call.Name != "" {
		return flattenedToolName(call.Namespace, call.Name)
	}

	return call.Name
}

func flattenedToolName(namespace, name string) string {
	return namespace + "_" + name
}

func hasNested(tools []Tool) bool {
	for _, t := range tools {
		if len(t.Tools) > 0 {
			return true
		}
	}
	return false
}
