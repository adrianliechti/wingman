// Package adapter preserves the client's completion contract on each
// upstream attempt, before the router commits any output.
package adapter

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools"
	"github.com/google/jsonschema-go/jsonschema"
)

type Protocol struct {
	Tools       tools.Adapter
	MediaOutput bool
	Compaction  CompactionMode
}

type CompactionMode uint8

const (
	TextHistory CompactionMode = iota
	EncryptedCompaction
	NativeCompaction
)

func (p Protocol) Complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions, next tools.CompleteFunc) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		if !p.MediaOutput && options != nil && options.OutputOptions != nil {
			for _, m := range options.OutputOptions.Modalities {
				if m != provider.OutputText {
					yield(nil, provider.InvalidRequest(fmt.Errorf("this model does not support %q output", m)))
					return
				}
			}
		}
		input, err := p.history(messages)
		if err != nil {
			yield(nil, provider.InvalidRequest(err))
			return
		}
		stream := p.Tools.Complete(ctx, input, options, next)
		if options == nil || options.Schema == nil || options.Schema.Strict == nil || !*options.Schema.Strict {
			stream(yield)
			return
		}
		validateOutput(ctx, options.Schema.Properties, stream, yield)
	}
}

// The signature adapter has already removed foreign signatures. Prefer a
// readable summary over sending opaque state to an incompatible protocol.
func (p Protocol) history(messages []provider.Message) ([]provider.Message, error) {
	if p.Compaction == NativeCompaction {
		return messages, nil
	}
	var result []provider.Message
	for i, m := range messages {
		cloned := false
		for j, part := range m.Content {
			c := part.Compaction
			if c == nil {
				continue
			}
			if c.Content == "" {
				if p.Compaction == EncryptedCompaction && c.Signature != "" {
					continue
				}
				return nil, errors.New("this model cannot replay encrypted compaction without a readable summary")
			}
			if m.Role != provider.MessageRoleAssistant && m.Role != provider.MessageRoleUser {
				return nil, errors.New("compaction requires a user or assistant message")
			}
			if result == nil {
				result = slices.Clone(messages)
			}
			if !cloned {
				result[i].Content = slices.Clone(m.Content)
				cloned = true
			}
			part.Text, part.Compaction = c.Content, nil
			result[i].Content[j] = part
		}
	}
	if result == nil {
		return messages, nil
	}
	return result, nil
}

// Strict schemas can lose constraints during conversion. Check the original
// schema locally before exposing any answer, including to streaming clients.
func validateOutput(ctx context.Context, properties map[string]any, stream iter.Seq2[*provider.Completion, error], yield func(*provider.Completion, error) bool) {
	schema, err := resolveSchema(properties)
	if err != nil {
		yield(nil, provider.InvalidRequest(fmt.Errorf("invalid output schema: %w", err)))
		return
	}
	var acc provider.CompletionAccumulator
	started := false
	for chunk, err := range stream {
		if err != nil {
			yield(nil, err)
			return
		}
		if chunk != nil {
			if !started && chunk.Message != nil && len(chunk.Message.Content) > 0 {
				started = true
				provider.NotifyPending(ctx)
			}
			acc.Add(*chunk)
		}
	}
	result := acc.Result()
	switch result.Status {
	case provider.CompletionStatusFailed, provider.CompletionStatusIncomplete, provider.CompletionStatusRefused:
		yield(result, nil)
		return
	}
	switch result.StopReason {
	case provider.StopReasonToolUse, provider.StopReasonPauseTurn, provider.StopReasonCompaction, provider.StopReasonRefusal:
		yield(result, nil)
		return
	}
	if len(result.Message.ToolCalls()) == 0 && result.Message.Refusal() == "" {
		var value any
		if err := json.Unmarshal([]byte(result.Text()), &value); err != nil || schema.Validate(value) != nil {
			// Preserve accounting on failed attempts without exposing the answer.
			result.Message = nil
			yield(result, provider.InvalidResponse("model output does not match the requested JSON schema"))
			return
		}
	}
	yield(result, nil)
}

func resolveSchema(properties map[string]any) (*jsonschema.Resolved, error) {
	data, err := json.Marshal(properties)
	if err != nil {
		return nil, err
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, err
	}
	return schema.Resolve(nil)
}
