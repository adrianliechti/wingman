package openai

import (
	"fmt"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/openai/openai-go/v4/responses"
)

// Responses can omit the default "functions" namespace on output. Restore
// it before decoding custom inputs, but never shadow a top-level function.
func defaultNamespaceTools(tools []provider.Tool) map[string]bool {
	var names map[string]bool
	for _, tool := range tools {
		if tool.Name == "functions" && len(tool.Tools) > 0 {
			if names == nil {
				names = make(map[string]bool)
			}
			for _, child := range tool.Tools {
				names[child.Name] = true
			}
		}
	}
	if names != nil {
		for _, tool := range tools {
			if len(tool.Tools) == 0 {
				delete(names, tool.Name)
			}
		}
	}
	return names
}

// Completed items retain their stream positions when a lifecycle snapshot
// refreshes them. A function call can acquire an item ID after its call ID.
type responseItemKey struct{ kind, id, callID string }

func itemKey(item responses.ResponseOutputItemUnion) responseItemKey {
	key := responseItemKey{item.Type, item.ID, item.CallID}
	if item.Type == "function_call" {
		key.id = ""
	}
	return key
}

type completedResponseOutput struct {
	defaultTools map[string]bool
	open         map[responseItemKey]bool

	items     map[int64]responses.ResponseOutputItemUnion
	positions map[responseItemKey]int64
	refreshed bool
}

// Use the same identity on item.added, item.done and terminal snapshots.
func (o *completedResponseOutput) toolCall(item responses.ResponseFunctionToolCall) provider.ToolCall {
	if item.Namespace == "" && o.defaultTools[item.Name] {
		item.Namespace = "functions"
	}
	return provider.ToolCall{ID: item.CallID, Name: item.Name, Namespace: item.Namespace, Async: item.Async, Arguments: item.Arguments}
}

// A terminal snapshot can update an item without changing its arguments.
// Retain item.done statuses when the terminal response omits them.
func (o *completedResponseOutput) toolStatuses(final []responses.ResponseOutputItemUnion, status provider.CompletionStatus) map[string]provider.CompletionStatus {
	var statuses map[string]provider.CompletionStatus
	record := func(kind, id, state string) {
		if kind != "function_call" || id == "" || state == "" {
			return
		}
		if statuses == nil {
			statuses = make(map[string]provider.CompletionStatus)
		}
		statuses[id] = provider.CompletionStatusIncomplete
		if state == "completed" {
			statuses[id] = provider.CompletionStatusCompleted
		}
	}
	for _, item := range o.items {
		record(item.Type, item.CallID, item.Status)
	}
	if status == provider.CompletionStatusIncomplete {
		for key := range o.open {
			record(key.kind, key.callID, "incomplete")
		}
	}
	for _, item := range final {
		record(item.Type, item.CallID, item.Status)
	}
	return statuses
}

func (o *completedResponseOutput) start(item responses.ResponseOutputItemUnion) {
	key := itemKey(item)
	if key.id == "" && key.callID == "" {
		return
	}
	if o.open == nil {
		o.open = make(map[responseItemKey]bool)
	}
	o.open[key] = true
}

func (o *completedResponseOutput) add(index int64, item responses.ResponseOutputItemUnion) error {
	if o.items == nil {
		o.items = make(map[int64]responses.ResponseOutputItemUnion)
		o.positions = make(map[responseItemKey]int64)
	}
	key := itemKey(item)
	delete(o.open, key)
	// Compatible providers can omit IDs on server-side tool results.
	if old, exists := o.items[index]; exists {
		delete(o.positions, itemKey(old))
	}
	if key.id != "" || key.callID != "" {
		if other, exists := o.positions[key]; exists && other != index {
			return fmt.Errorf("openai: duplicate output identity at positions %d and %d", other, index)
		}
		o.positions[key] = index
	}
	o.items[index] = item
	return nil
}

func (o *completedResponseOutput) position(item responses.ResponseOutputItemUnion) (int64, bool, error) {
	index, exists := o.positions[itemKey(item)]
	if !exists {
		return 0, false, nil
	}
	old := o.items[index]
	if old.ID != item.ID && !(old.ID == "" && item.Type == "function_call") {
		return 0, false, fmt.Errorf("openai: item ID changed for %s", item.CallID)
	}
	return index, true, nil
}

func (o *completedResponseOutput) refresh(items []responses.ResponseOutputItemUnion) (provider.ReasoningSnapshots, error) {
	var snapshots provider.ReasoningSnapshots
	seen := make(map[responseItemKey]bool, len(items))
	for _, item := range items {
		key := itemKey(item)
		if seen[key] {
			return nil, fmt.Errorf("openai: duplicate item in lifecycle output: %v", key)
		}
		seen[key] = true
		index, known, err := o.position(item)
		if err != nil {
			return nil, err
		}
		if !known {
			continue
		}
		o.items[index] = item
		o.refreshed = true
		if item.Type == "reasoning" && item.EncryptedContent != "" {
			if snapshots == nil {
				snapshots = make(provider.ReasoningSnapshots)
			}
			snapshots[item.ID] = terminalReasoning(item.AsReasoning())
		}
	}
	return snapshots, nil
}

// Decode a full snapshot in its own order, independently of deltas which have
// already gone to clients. An empty output array is an authoritative empty turn.
func (o *completedResponseOutput) content(items []responses.ResponseOutputItemUnion, status provider.CompletionStatus, signatures map[string]string, calls map[string]provider.ToolCall) []provider.Content {
	if len(items) == 0 {
		return []provider.Content{}
	}
	var acc provider.CompletionAccumulator
	var parts []provider.Content
	for _, output := range items {
		switch item := output.AsAny().(type) {
		case responses.ResponseOutputMessage:
			for _, p := range item.Content {
				c := provider.Content{MessageID: item.ID, Phase: provider.MessagePhase(item.Phase)}
				switch p.Type {
				case "output_text":
					c.Text, c.TextPresent = p.Text, true
				case "refusal":
					c.Refusal = p.Refusal
				default:
					continue
				}
				parts = append(parts, c)
			}
		case responses.ResponseReasoningItem:
			r := terminalReasoning(item)
			if r.Signature == "" {
				r.Signature = signatures[r.ID]
			}
			parts = append(parts, provider.ReasoningContent(r))
		case responses.ResponseCompactionItem:
			if item.EncryptedContent != "" {
				parts = append(parts, provider.CompactionContent(provider.Compaction{ID: item.ID, Signature: item.EncryptedContent}))
			}
		case responses.ResponseFunctionToolCall:
			call := o.toolCall(item)
			if !responseHasArguments(output) {
				call.Arguments = calls[call.ID].Arguments
			}
			parts = append(parts, provider.ToolCallContent(call))
		}
	}
	acc.Add(provider.Completion{Status: status, Message: &provider.Message{Content: parts}})
	content := acc.Result().Message.Content
	if content == nil {
		content = []provider.Content{}
	}
	return content
}

func responseHasArguments(item responses.ResponseOutputItemUnion) bool {
	return item.Type != "function_call" || item.JSON.Arguments.Valid()
}
