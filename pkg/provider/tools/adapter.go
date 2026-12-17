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
	NativeAllowed        bool
	StrictCustom         bool // Enforce the single string argument used for freeform inputs.
	FunctionErrorsAsText bool // The target has no error field for function results.
	TextOnlyErrors       bool // A failure flag cannot accompany images or files.
	Async                provider.AsyncToolSupport
}

type CompleteFunc func(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error]

func (a Adapter) Complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions, next CompleteFunc) iter.Seq2[*provider.Completion, error] {
	return toolsearch.Complete(ctx, messages, options, func(input []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return a.complete(ctx, input, opts, next)
	})
}

func (a Adapter) complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions, next CompleteFunc) iter.Seq2[*provider.Completion, error] {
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
		stream := toolsetStream(ctx, input, opts, next)
		if options != nil {
			restore := custom.Restore
			if a.StrictCustom {
				restore = custom.RestoreStrict
			}
			stream = normalizeCalls(options.Tools, restore(options.Tools, stream))
		}
		if len(async) == 0 && !restricted {
			stream(yield)
			return
		}
		var calls map[string]bool
		if restricted {
			calls = make(map[string]bool)
		}
		for delta, err := range stream {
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
			if delta != nil && err == nil && len(async) > 0 {
				delta, err = delta.MapToolCalls(func(c *provider.ToolCall) error {
					c.Async = c.Async || async[provider.FlattenToolName(*c)]
					return nil
				})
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

func (a Adapter) prepare(messages []provider.Message, options *provider.CompleteOptions) ([]provider.Message, *provider.CompleteOptions, asyncNames, error) {
	if options == nil {
		options = &provider.CompleteOptions{}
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
	adaptAsync := source == provider.AsyncByResult || source != a.Async
	var async asyncNames
	for _, tool := range provider.FlattenTools(options.Tools) {
		if tool.Kind != provider.ToolKindFunction && clientFunction(tool.Kind) == nil {
			return nil, nil, nil, provider.UnsupportedToolError(tool)
		}
		if adaptAsync && tool.Async != nil && *tool.Async {
			if async == nil {
				async = make(asyncNames)
			}
			async[tool.Name] = true
		}
	}
	if adaptAsync {
		input, err := pairedHistory(messages, async, source == provider.AsyncByResult)
		if err != nil {
			return nil, nil, nil, err
		}
		messages = input
	}

	if tools := a.declarations(computeruse.WithScreen(options.Tools, messages), adaptAsync); tools != nil {
		options = new(*options)
		options.Tools = tools
	}
	return a.functionHistory(messages, adaptAsync), options, async, nil
}

// Client-executed tools always use the client's argument
// schema. Lower them after discovery and validation on every attempt,
// including when the target supports the source async protocol natively.
func (a Adapter) declarations(tools []provider.Tool, adaptAsync bool) []provider.Tool {
	var result []provider.Tool
	for i, tool := range tools {
		children := a.declarations(tool.Tools, adaptAsync)
		if fn := clientFunction(tool.Kind); fn != nil {
			strict := a.StrictCustom && tool.Kind == provider.ToolKindCustom
			tool = fn(tool)
			if strict {
				tool.Strict = new(true)
				tool.Parameters["additionalProperties"] = false
			}
		} else if children == nil && (!adaptAsync || tool.Async == nil) {
			continue
		}
		if adaptAsync {
			tool.Async = nil
		}
		if children != nil {
			tool.Tools = children
		}
		if result == nil {
			result = slices.Clone(tools)
		}
		result[i] = tool
	}
	return result
}

// These tools always become ordinary functions, for both declarations
// and history. Other kinds depend on the target protocol.
func clientFunction(kind provider.ToolKind) func(provider.Tool) provider.Tool {
	switch kind {
	case provider.ToolKindWait:
		return waitFunction
	case provider.ToolKindComputer:
		return computeruse.FunctionTool
	case provider.ToolKindCustom:
		return custom.FunctionTool
	case provider.ToolKindTextEditor:
		return texteditor.FunctionTool
	case provider.ToolKindShell:
		return shell.FunctionTool
	default:
		return nil
	}
}

// Function converts an individual declaration outside a completion attempt.
func Function(t provider.Tool) (provider.Tool, error) {
	if t.Kind == provider.ToolKindFunction {
		return t, nil
	}
	if fn := clientFunction(t.Kind); fn != nil {
		return fn(t), nil
	}
	return provider.Tool{}, provider.UnsupportedToolError(t)
}

// Some namespace-aware APIs reserve "computer" and "browser". Keep the
// public names in discovery, then alias declarations and history together.
func toolsetStream(ctx context.Context, input []provider.Message, opts *provider.CompleteOptions, next CompleteFunc) iter.Seq2[*provider.Completion, error] {
	var aliases map[string]string
	for i, t := range opts.Tools {
		if len(t.Tools) == 0 || t.Dialect != computeruse.DialectAnthropic {
			continue
		}
		if aliases == nil {
			aliases = make(map[string]string)
			opts = new(*opts)
			opts.Tools = slices.Clone(opts.Tools)
		}
		alias := "wingman_" + t.Name
		aliases[alias] = t.Name
		opts.Tools[i].Name = alias
	}
	if len(aliases) == 0 {
		return next(ctx, input, opts)
	}
	input = slices.Clone(input)
	for i, m := range input {
		changed := false
		for j, part := range m.Content {
			c := part.ToolCall
			if c == nil || aliases["wingman_"+c.Namespace] == "" {
				continue
			}
			if !changed {
				input[i].Content = slices.Clone(m.Content)
				changed = true
			}
			clone := *c
			clone.Namespace = "wingman_" + c.Namespace
			input[i].Content[j].ToolCall = &clone
		}
	}
	return func(yield func(*provider.Completion, error) bool) {
		for d, err := range next(ctx, input, opts) {
			if err == nil && d != nil {
				d, err = d.MapToolCalls(func(c *provider.ToolCall) error {
					if name := aliases[c.Namespace]; name != "" {
						c.Namespace = name
					}
					return nil
				})
			}
			if !yield(d, err) {
				return
			}
		}
	}
}
