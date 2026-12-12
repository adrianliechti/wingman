// Package tools adapts a client's tool protocol for one upstream attempt.
// Apply it after routing so retries always start from the client's history.
package tools

import (
	"context"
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
	NativeSearch bool
	Async        provider.AsyncToolSupport
}

type completeFunc func(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error]

func (a Adapter) Complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions, next completeFunc) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		input, opts, async, err := a.prepare(messages, options)
		if err != nil {
			yield(nil, provider.InvalidRequest(err))
			return
		}
		if len(async) == 0 {
			next(ctx, input, opts)(yield)
			return
		}
		for delta, err := range next(ctx, input, opts) {
			if delta != nil {
				// An upstream can replace streamed content with a final snapshot.
				// Keep the same client declaration on both representations.
				if delta.Message != nil {
					if content := async.mark(delta.Message.Content); content != nil {
						delta = new(*delta)
						delta.Message = new(*delta.Message)
						delta.Message.Content = content
					}
				}
				if content := async.mark(delta.Output); content != nil {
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

type asyncNames map[string]bool

func (names asyncNames) mark(content []provider.Content) []provider.Content {
	var result []provider.Content
	for i, part := range content {
		if call := part.ToolCall; call != nil && !call.Async && names[provider.FlattenToolName(*call)] {
			if result == nil {
				result = slices.Clone(content)
			}
			result[i].ToolCall = new(*call)
			result[i].ToolCall.Async = true
		}
	}
	return result
}

func (a Adapter) prepare(messages []provider.Message, options *provider.CompleteOptions) ([]provider.Message, *provider.CompleteOptions, asyncNames, error) {
	if options == nil {
		options = &provider.CompleteOptions{}
	}
	// A search result may introduce a new async declaration. Expose that
	// catalog as functions when the upstream can't replay the declaration.
	if !a.NativeSearch || a.Async != provider.AsyncByDeclaration && toolsearch.HasAsyncResults(messages) {
		messages, options = toolsearch.Inline(messages, options)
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
