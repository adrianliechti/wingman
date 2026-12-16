package tools

import (
	"encoding/json/jsontext"
	"fmt"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
	"github.com/adrianliechti/wingman/pkg/provider/tools/shell"
)

func waitFunction(t provider.Tool) provider.Tool {
	limit := t.MaxWaitSeconds
	timeout := map[string]any{"type": "integer", "minimum": 1}
	if limit != nil {
		timeout["maximum"] = *limit
	}
	return provider.Tool{
		Name: "wait",
		// Responses otherwise makes every property required.
		Strict: new(false),
		Description: "Wait for a running tool to report progress or finish. The client handles the wait. " +
			"Use the optional timeout_seconds to limit this wait. Do not restart a running tool.",
		Parameters: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{"timeout_seconds": timeout},
		},
	}
}

// FunctionHistory encodes tool evidence for APIs that accept function calls
// but do not run the completion adapter, such as decisions.
func (a Adapter) FunctionHistory(messages []provider.Message) []provider.Message {
	return a.functionHistory(messages, true)
}

// Rewrite positional declarations, calls and results together. Clone only
// changed turns so another route can replay the original client history.
func (a Adapter) functionHistory(messages []provider.Message, adaptAsync bool) []provider.Message {
	var out []provider.Message
	for i, message := range messages {
		var content []provider.Content
		for j, part := range message.Content {
			switch {
			case part.AdditionalTools != nil:
				tools := a.declarations(part.AdditionalTools.Tools, adaptAsync)
				if tools == nil {
					continue
				}
				part.AdditionalTools = new(*part.AdditionalTools)
				part.AdditionalTools.Tools = tools
			case part.ToolCall != nil && clientFunction(part.ToolCall.Kind) != nil:
				part.ToolCall = new(*part.ToolCall)
				switch part.ToolCall.Kind {
				case provider.ToolKindCustom:
					// The public custom argument is always text, even when the
					// text itself looks exactly like a JSON input wrapper.
					part.ToolCall.Arguments = custom.Wrap(part.ToolCall.Arguments)
				case provider.ToolKindShell:
					part.ToolCall.Arguments = shell.Normalize(part.ToolCall.Name, part.ToolCall.Arguments)
				}
				part.ToolCall.Kind = provider.ToolKindFunction
			case part.ToolResult != nil:
				failed := part.ToolResult.Status == provider.ToolResultFailed
				failedMedia := a.TextOnlyErrors && failed &&
					slices.ContainsFunc(part.ToolResult.Parts, func(p provider.Part) bool { return p.File != nil })
				// Ordinary functions need no schema conversion, but an is_error
				// flag would disappear on OpenAI. Search already renders its
				// failure in the result and retains its execution mode.
				markFailure := a.FunctionErrorsAsText && failed && part.ToolResult.Execution == ""
				if !failedMedia && !markFailure && clientFunction(part.ToolResult.Kind) == nil {
					continue
				}
				result := new(*part.ToolResult)
				if result.Kind == provider.ToolKindComputer && jsontext.Value(result.Payload).IsValid() {
					result.Parts = append([]provider.Part{{Text: `{"acknowledged_safety_checks":` + string(result.Payload) + "}"}}, result.Parts...)
					result.Payload = nil
				}
				result.Kind = provider.ToolKindFunction
				if failedMedia || markFailure {
					result.Parts = append([]provider.Part{{Text: "Tool execution failed.\n"}}, result.Parts...)
				}
				if failedMedia {
					// Keep the screenshot in tool output, never in a user message.
					result.Status = provider.ToolResultCompleted
				}
				part.ToolResult = result
			default:
				continue
			}
			if out == nil {
				out = slices.Clone(messages)
			}
			if content == nil {
				content = slices.Clone(message.Content)
				out[i].Content = content
			}
			content[j] = part
		}
	}
	if out == nil {
		return messages
	}
	return out
}

// Some APIs require exactly one result immediately after each call. Build
// that view from the replayed history, keeping all tool data in tool results.
// Never dispatch another call or promote tool output to user instructions.
func pairedHistory(messages []provider.Message, async asyncNames, wait bool) ([]provider.Message, error) {
	jobs := make(map[string]*job)
	// A Responses call opts in at declaration time. A Messages call opts
	// in only when the client supplies its first running result.
	for i, message := range messages {
		for _, part := range message.Content {
			if call := part.ToolCall; call != nil && (call.Async || async[provider.FlattenToolName(*call)]) {
				if call.ID == "" || jobs[call.ID] != nil || message.Role != provider.MessageRoleAssistant {
					return nil, fmt.Errorf("invalid or duplicate async tool call ID %q", call.ID)
				}
				jobs[call.ID] = &job{callAt: i, kind: call.Kind}
			}
			result := part.ToolResult
			if result == nil {
				continue
			}
			j := jobs[result.ID]
			if j == nil && result.Status == provider.ToolResultRunning {
				// Validate already matched this result to a declared client function.
				j = &job{callAt: -1}
				jobs[result.ID] = j
			}
			if j != nil {
				if message.Role != provider.MessageRoleUser || j.final {
					return nil, fmt.Errorf("unexpected result for async call %q", result.ID)
				}
				j.add(part)
			}
		}
	}
	if len(jobs) == 0 {
		return messages, nil
	}

	var out []provider.Message
	var pending []provider.Content
	for i, message := range messages {
		if len(pending) > 0 && message.Role != provider.MessageRoleUser {
			out = append(out, provider.Message{Role: provider.MessageRoleUser, Content: pending})
			pending = nil
		}
		content := pending
		pending = nil
		for _, part := range message.Content {
			if result := part.ToolResult; result != nil && jobs[result.ID] != nil {
				if jobs[result.ID].callAt >= i {
					return nil, fmt.Errorf("result precedes async tool call %q", result.ID)
				}
				continue
			}
			if call := part.ToolCall; call != nil && jobs[call.ID] != nil {
				copy := *call
				copy.Async = false
				part.ToolCall = &copy
				pending = append(pending, jobs[call.ID].output(call.ID, wait))
			}
			content = append(content, part)
		}
		// Drop empty historical turns. A final late result alone needs a
		// user turn to resume generation after the last assistant message.
		if i == len(messages)-1 && message.Role == provider.MessageRoleUser && len(content) == 0 && provider.EndsWithAssistantTurn(out) {
			content = append(content, provider.TextContent("An earlier tool has an update. Use its updated result above."))
		}
		if len(content) != 0 {
			message.Content = content
			out = append(out, message)
		}
	}
	if len(pending) != 0 {
		out = append(out, provider.Message{Role: provider.MessageRoleUser, Content: pending})
	}
	return out, nil
}

type job struct {
	callAt   int
	kind     provider.ToolKind
	progress []provider.Part
	last     provider.Content
	final    bool
}

func (j *job) add(part provider.Content) {
	j.last = part
	result := part.ToolResult
	j.final = result.Status != provider.ToolResultRunning
	if !j.final {
		j.progress = append(j.progress, provider.Part{Text: "\n[progress] "})
		j.progress = append(j.progress, result.Parts...)
	}
}

func (j *job) output(id string, wait bool) provider.Content {
	if j.final && len(j.progress) == 0 {
		return j.last
	}
	result := provider.ToolResult{ID: id, Kind: j.kind}
	if j.final {
		result = *j.last.ToolResult
		// Some upstreams have no dedicated failure field for functions.
		label := "\n[final result] "
		if result.Status == provider.ToolResultFailed {
			label = "\n[failed] "
		}
		parts := append(j.progress, provider.Part{Text: label})
		result.Parts = append(parts, result.Parts...)
	} else {
		status := "\nThis tool is still running. Do not repeat the call. Answer independent requests while the result is pending."
		if wait {
			status += " Call wait if you need the result."
		}
		result.Parts = append(j.progress, provider.Part{Text: status})
	}
	part := j.last
	part.ToolResult = &result
	return part
}
