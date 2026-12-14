package custom

import (
	"iter"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/stretchr/testify/require"
)

func fragments(chunks ...*provider.Completion) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		for _, chunk := range chunks {
			if !yield(chunk, nil) {
				return
			}
		}
	}
}

func fragment(id, namespace, name, args string) *provider.Completion {
	call := provider.ToolCall{ID: id, Name: name, Namespace: namespace, Arguments: args}
	return &provider.Completion{Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{provider.ToolCallContent(call)}}}
}

func TestCustomInterleavedArguments(t *testing.T) {
	tools := []provider.Tool{
		{Name: "files", Tools: []provider.Tool{{Kind: provider.ToolKindCustom, Name: "edit"}}},
		{Name: "files_edit"},
	}
	const literal = `{"input":"nested"}`
	first := fragment("a", "files", "edit", `{"input":"one\`)
	stream := fragments(
		first,
		fragment("b", "files", "edit", `{"in`),
		fragment("c", "", "files_edit", Wrap("ordinary")),
		fragment("b", "", "", Wrap(literal)[4:]),
		fragment("a", "files", "edit", `ntwo"}`),
		fragment("a", "", "", " \n"),
		fragment("d", "files", "edit", Wrap("")),
	)
	text := map[string]string{}
	for chunk, err := range Restore(tools, stream) {
		require.NoError(t, err)
		call := chunk.Message.Content[0].ToolCall
		kind := provider.ToolKindCustom
		if call.ID == "c" {
			kind = provider.ToolKindFunction
		}
		require.Equal(t, kind, call.Kind)
		text[call.ID] += call.Arguments
	}
	require.Equal(t, map[string]string{"a": "one\ntwo", "b": literal, "c": Wrap("ordinary"), "d": ""}, text)
	require.Equal(t, `{"input":"one\`, first.Message.Content[0].ToolCall.Arguments)
}

func TestCustomSnapshotAndIncompleteInput(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, snapshot, want string
		truncated, invalid           bool
	}{
		{"snapshot", Wrap("full"), Wrap("full"), "full", false, false},
		{"snapshot completes prefix", `{"input":"f`, Wrap("full"), "full", false, false},
		{"truncated escape", `{"input":"part\u2`, "", "part", true, false},
		{"completed with missing bytes", `{"input":"part`, "", "", false, true},
		{"extra property", `{"input":"a","other":"b"}`, "", "", false, true},
		{"omitted input", `{}`, "", "", false, false},
		{"null input", `{"input":null}`, "", "", false, true},
		{"invalid snapshot", Wrap("full"), `{"input":null}`, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := []provider.Tool{{Kind: provider.ToolKindCustom, Name: "edit"}}
			last := &provider.Completion{Status: provider.CompletionStatusCompleted}
			if tc.truncated {
				last.Status = provider.CompletionStatusIncomplete
			}
			if tc.snapshot != "" {
				last.Output = fragment("id", "", "edit", tc.snapshot).Message.Content
			}
			var got string
			var failed bool
			for chunk, err := range Restore(tools, fragments(fragment("id", "", "edit", tc.prefix), last)) {
				if err != nil {
					failed = true
					break
				}
				if chunk.Message != nil {
					got += chunk.Message.Content[0].ToolCall.Arguments
				}
				if chunk.Output != nil {
					require.Equal(t, tc.want, chunk.Output[0].ToolCall.Arguments)
					require.Equal(t, provider.ToolKindCustom, chunk.Output[0].ToolCall.Kind)
				}
			}
			require.Equal(t, tc.invalid, failed)
			if !failed {
				require.Equal(t, tc.want, got)
			}
		})
	}
}
