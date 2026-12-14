// Package tools adapts a client's tool protocol for one upstream attempt.
// Apply it after routing so retries always start from the client's history.
package tools

import (
	"context"
	"errors"
	"iter"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/computeruse"
	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
	"github.com/adrianliechti/wingman/pkg/provider/tools/shell"
	"github.com/adrianliechti/wingman/pkg/provider/tools/texteditor"
	"github.com/adrianliechti/wingman/pkg/provider/tools/toolsearch"
)

// Adapter describes features that the target protocol can carry directly.
// The zero value works with ordinary JSON function tools.
type Adapter struct {
	NativeSearch     bool
	NativeReferences bool // Function results can directly reference deferred tools.
	NativeAllowed    bool
	Async            provider.AsyncToolSupport
}

type CompleteFunc func(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error]

func (a Adapter) Complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions, next CompleteFunc) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		input, opts, async, err := a.prepare(messages, options)
		if err != nil {
			yield(nil, provider.InvalidRequest(err))
			return
		}
		choice := opts.ToolOptions
		restricted := choice != nil && (len(choice.Allowed) > 0 || choice.Choice == provider.ToolChoiceNone)
		if restricted && !a.NativeAllowed && len(choice.Allowed) > 0 {
			opts = new(*opts)
			opts.Tools = allowedTools(opts.Tools, choice.Allowed)
			if len(opts.Tools) == 0 {
				yield(nil, provider.InvalidRequest(errors.New("tool_choice does not match any declared tool")))
				return
			}
		}
		metadata := callMetadata{async: async}
		if options != nil {
			for _, t := range options.Tools {
				if t.Kind != provider.ToolKindToolSearch {
					continue
				}
				if t.Execution == "client" {
					metadata.clientSearch = true
				} else if t.Name != "" {
					metadata.hostedSearch = t.Name
				}
			}
		}
		restore := len(async) > 0 || metadata.clientSearch || metadata.hostedSearch != ""
		if !restore && !restricted {
			next(ctx, input, opts)(yield)
			return
		}
		var calls map[string]bool
		if restricted {
			calls = make(map[string]bool)
		}
		for delta, err := range next(ctx, input, opts) {
			if delta != nil && err == nil && restricted {
				if delta.Message != nil {
					err = checkCalls(delta.Message.Content, choice, calls)
				}
				if err == nil && delta.Output != nil {
					err = checkCalls(delta.Output, choice, nil)
				}
				if err != nil {
					yield(nil, err)
					return
				}
			}
			if delta != nil && restore {
				// An upstream can replace streamed content with a final snapshot.
				// Keep the same client declaration on both representations.
				if delta.Message != nil {
					if content := metadata.mark(delta.Message.Content); content != nil {
						delta = new(*delta)
						delta.Message = new(*delta.Message)
						delta.Message.Content = content
					}
				}
				if content := metadata.mark(delta.Output); content != nil {
					delta = new(*delta)
					delta.Output = content
				}
			}
			if !yield(delta, err) {
				return
			}
		}
	}
}

// Keep namespaces intact so the stream decoder can restore the client name.
func allowedTools(tools []provider.Tool, names []string) []provider.Tool {
	var result []provider.Tool
	for _, t := range tools {
		if len(t.Tools) == 0 {
			if slices.Contains(names, t.Name) {
				result = append(result, t)
			}
			continue
		}
		children := t.Tools
		t.Tools = nil
		for _, child := range children {
			name := provider.FlattenToolName(provider.ToolCall{Namespace: t.Name, Name: child.Name})
			if slices.Contains(names, name) {
				t.Tools = append(t.Tools, child)
			}
		}
		if len(t.Tools) > 0 {
			result = append(result, t)
		}
	}
	return result
}

// Argument fragments may omit the name only after an authorized call.
// Terminal snapshots are independent, so recheck every name there.
func checkCalls(parts []provider.Content, choice *provider.ToolOptions, calls map[string]bool) error {
	for _, part := range parts {
		call := part.ToolCall
		if call == nil || call.Name == "" && calls[call.ID] {
			continue
		}
		if choice.Choice == provider.ToolChoiceNone || !slices.Contains(choice.Allowed, provider.FlattenToolName(*call)) {
			return provider.InvalidResponse("upstream returned a tool call outside tool_choice")
		}
		if calls != nil {
			calls[call.ID] = true
		}
	}
	return nil
}

type asyncNames map[string]bool

type callMetadata struct {
	async        asyncNames
	clientSearch bool
	hostedSearch string
}

func (m callMetadata) mark(content []provider.Content) []provider.Content {
	var result []provider.Content
	for i, part := range content {
		if part.ToolCall == nil {
			continue
		}
		call := *part.ToolCall
		// The function used to emulate client search must still be answered
		// by the caller. Hosted Responses searches lose the declared Claude
		// variant (regex or BM25) on the upstream wire.
		if call.Name == toolsearch.Name && call.Namespace == "" {
			switch {
			case m.clientSearch && call.Kind == provider.ToolKindFunction:
				call.Kind, call.Execution = provider.ToolKindToolSearch, "client"
			case m.hostedSearch != "" && call.Kind == provider.ToolKindToolSearch && call.Execution != "client":
				call.Name = m.hostedSearch
			}
		}
		if len(m.async) > 0 && m.async[provider.FlattenToolName(call)] {
			call.Async = true
		}
		if call == *part.ToolCall {
			continue
		}
		if result == nil {
			result = slices.Clone(content)
		}
		result[i].ToolCall = &call
	}
	return result
}

func (a Adapter) prepare(messages []provider.Message, options *provider.CompleteOptions) ([]provider.Message, *provider.CompleteOptions, asyncNames, error) {
	if options == nil {
		options = &provider.CompleteOptions{}
	}
	// A search result may introduce a new async declaration. Expose that
	// catalog as functions when the upstream can't replay the declaration.
	filter := !a.NativeAllowed && options.ToolOptions != nil && len(options.ToolOptions.Allowed) > 0
	if filter || !a.NativeSearch || a.Async != provider.AsyncByDeclaration && toolsearch.HasAsyncResults(messages) {
		messages, options = toolsearch.Inline(messages, options)
	} else if !a.NativeReferences {
		options = toolsearch.LoadReferences(messages, options)
	}

	// Validate the source contract before replacing any declarations. A
	// running result still requires the original function, call ID and wait.
	source := provider.AsyncByDeclaration
	for _, tool := range options.Tools {
		if tool.Kind == provider.ToolKindWait {
			source = provider.AsyncByResult
			break
		}
	}
	if err := source.Validate(options.Tools, messages); err != nil {
		return nil, nil, nil, err
	}
	if source == a.Async {
		return messages, options, nil, nil
	}

	var async asyncNames
	for _, tool := range provider.FlattenTools(options.Tools) {
		if tool.Async != nil && *tool.Async {
			if async == nil {
				async = make(asyncNames)
			}
			async[tool.Name] = true
		}
	}
	if tools := declarations(options.Tools); tools != nil {
		adapted := *options
		adapted.Tools = tools
		options = &adapted
	}
	input, err := pairedHistory(messages, async, source == provider.AsyncByResult)
	return input, options, async, err
}

// declarations returns a private slice only when a declaration changes.
func declarations(tools []provider.Tool) []provider.Tool {
	var result []provider.Tool
	for i, tool := range tools {
		children := declarations(tool.Tools)
		if tool.Kind != provider.ToolKindWait && tool.Async == nil && children == nil {
			continue
		}
		if result == nil {
			result = slices.Clone(tools)
		}
		if tool.Kind == provider.ToolKindWait {
			result[i] = waitFunction(tool.MaxWaitSeconds)
		} else {
			result[i].Async = nil
			if children != nil {
				result[i].Tools = children
			}
		}
	}
	return result
}

// Function keeps the client's dialect when the upstream accepts JSON
// functions only. The stream decoder still needs the original kind.
func Function(t provider.Tool) (provider.Tool, error) {
	switch t.Kind {
	case provider.ToolKindFunction:
		return t, nil
	case provider.ToolKindTextEditor:
		return texteditor.FunctionTool(t), nil
	case provider.ToolKindComputer:
		return computeruse.FunctionTool(t), nil
	case provider.ToolKindShell:
		return shell.FunctionTool(t), nil
	case provider.ToolKindCustom:
		return custom.FunctionTool(t), nil
	default:
		return provider.Tool{}, provider.UnsupportedToolError(t)
	}
}
