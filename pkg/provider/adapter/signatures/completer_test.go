package signatures

import (
	"context"
	"iter"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/internal/toolid"
)

type captureCompleter struct {
	messages []provider.Message
	options  *provider.CompleteOptions

	reply *provider.Completion
}

func TestScopedAliasSignatureReplay(t *testing.T) {
	for _, alias := range []string{"my-model", "my model", "modèle", "模型"} {
		t.Run(alias, func(t *testing.T) {
			messages := []provider.Message{{Role: provider.MessageRoleAssistant, Content: []provider.Content{
				provider.ReasoningContent(provider.Reasoning{Content: provider.TextParts("thought"), Signature: provider.TagSignature(alias, "SIG")}),
				provider.CompactionContent(provider.Compaction{Content: "summary", Signature: provider.TagSignature(alias, "BLOB")}),
			}}}

			for _, target := range []string{alias, "other-model"} {
				inner := &captureCompleter{}
				for _, err := range ScopedTo(target, inner).Complete(t.Context(), messages, nil) {
					if err != nil {
						t.Fatal(err)
					}
				}
				wantReasoning, wantCompaction := "", ""
				if target == alias {
					wantReasoning, wantCompaction = "SIG", "BLOB"
				}
				content := inner.messages[0].Content
				if got := content[0].Reasoning.Signature; got != wantReasoning {
					t.Errorf("replay to %q: reasoning signature = %q, want %q", target, got, wantReasoning)
				}
				if got := content[1].Compaction.Signature; got != wantCompaction {
					t.Errorf("replay to %q: compaction signature = %q, want %q", target, got, wantCompaction)
				}
			}
		})
	}
}

func (c *captureCompleter) Complete(_ context.Context, messages []provider.Message, options *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		c.messages = messages
		c.options = options
		yield(c.reply, nil)
	}
}

func TestTerminalReasoningSignatureUsesResponseRealm(t *testing.T) {
	snapshots := provider.ReasoningSnapshots{"rs": {ID: "rs", Signature: "final", Summary: provider.TextParts("summary")}}
	message := &provider.Message{Content: []provider.Content{provider.ReasoningContent(provider.Reasoning{ID: "rs", Signature: "original", Summary: provider.TextParts("summary")})}}
	inner := &captureCompleter{reply: &provider.Completion{Message: message, ReasoningSnapshots: snapshots}}
	for _, tc := range []struct{ realm, want string }{{"alias", "@alias:final"}, {"", ""}} {
		for chunk, err := range ScopedTo(tc.realm, inner).Complete(t.Context(), nil, nil) {
			if err != nil {
				t.Fatal(err)
			}
			got := chunk.ReasoningSnapshots["rs"]
			if got.Signature != tc.want || got.SummaryText() != "summary" {
				t.Errorf("realm %q returned %+v", tc.realm, got)
			}
		}
		if snapshots["rs"].Signature != "final" || message.Content[0].Reasoning.Signature != "original" {
			t.Fatal("modified provider-owned output")
		}
	}
}

func TestCompleterStripsSignatures(t *testing.T) {
	inner := &captureCompleter{
		reply: &provider.Completion{
			Message: &provider.Message{
				Role: provider.MessageRoleAssistant,
				Content: []provider.Content{
					provider.ReasoningContent(provider.Reasoning{ID: "rs_2", Summary: provider.TextParts("thinking"), Signature: "fresh-blob"}),
					provider.ToolCallContent(provider.ToolCall{ID: "call_2::lookup::ZnJlc2gtc2ln", Name: "lookup"}),
					provider.TextContent("answer"),
				},
			},
		},
	}

	messages := []provider.Message{
		provider.UserMessage("hi"),
		{
			Role: provider.MessageRoleAssistant,
			Content: []provider.Content{
				provider.ReasoningContent(provider.Reasoning{ID: "rs_1", Signature: "foreign-blob"}),
				provider.ReasoningContent(provider.Reasoning{ID: "rs_r", Signature: "redacted-blob", Redacted: true}),
				provider.ReasoningContent(provider.Reasoning{ID: "rs_t", Content: provider.TextParts("kept thought"), Signature: "signed"}),
				provider.CompactionContent(provider.Compaction{ID: "cp_2", Content: "summary text", Signature: "signed"}),
				provider.ToolCallContent(provider.ToolCall{ID: "call_1::search::c2ln", Name: "search"}),
				provider.TextContent("hello"),
			},
		},
		{
			Role: provider.MessageRoleUser,
			Content: []provider.Content{
				provider.ToolResultContent(provider.ToolResult{ID: "call_1::search::c2ln"}),
			},
		},
	}

	options := &provider.CompleteOptions{
		ReasoningOptions:  &provider.ReasoningOptions{IncludeSignature: true, IncludeSummary: true},
		CompactionOptions: &provider.CompactionOptions{Threshold: 1000},
	}

	var got *provider.Completion
	for completion, err := range FromCompleter(inner).Complete(context.Background(), messages, options) {
		if err != nil {
			t.Fatal(err)
		}
		got = completion
	}

	assistant := inner.messages[1]
	if len(assistant.Content) != 4 {
		t.Fatalf("assistant contents: %+v", assistant.Content)
	}
	if r := assistant.Content[0].Reasoning; r == nil || r.Signature != "" || r.Text() != "kept thought" {
		t.Fatalf("reasoning content: %+v", assistant.Content[0].Reasoning)
	}
	if c := assistant.Content[1].Compaction; c == nil || c.Signature != "" || c.Content != "summary text" {
		t.Fatalf("compaction content: %+v", assistant.Content[1].Compaction)
	}
	if call := assistant.Content[2].ToolCall; call == nil || call.ID != "call_1::search" {
		t.Fatalf("tool call: %+v", call)
	}
	if assistant.Content[3].Text != "hello" {
		t.Fatalf("text content: %+v", assistant.Content[3])
	}
	if result := inner.messages[2].Content[0].ToolResult; result == nil || result.ID != "call_1::search" {
		t.Fatalf("tool result: %+v", result)
	}

	if inner.options.ReasoningOptions.IncludeSignature {
		t.Fatal("IncludeSignature must be cleared")
	}
	if !inner.options.ReasoningOptions.IncludeSummary {
		t.Fatal("IncludeSummary must be preserved")
	}
	if inner.options.CompactionOptions != nil {
		t.Fatal("compaction must be disabled when its continuation signature is stripped")
	}
	if !options.ReasoningOptions.IncludeSignature {
		t.Fatal("caller options must not be mutated")
	}
	if options.CompactionOptions == nil {
		t.Fatal("caller compaction options must not be mutated")
	}
	if messages[1].Content[0].Reasoning.Signature != "foreign-blob" {
		t.Fatal("caller messages must not be mutated")
	}
	if messages[1].Content[4].ToolCall.ID != "call_1::search::c2ln" {
		t.Fatal("caller tool id must not be mutated")
	}

	if len(got.Message.Content) != 3 {
		t.Fatalf("reply contents: %+v", got.Message.Content)
	}
	if r := got.Message.Content[0].Reasoning; r == nil || r.Signature != "" || r.SummaryText() != "thinking" {
		t.Fatalf("reply reasoning: %+v", got.Message.Content[0].Reasoning)
	}
	if call := got.Message.Content[1].ToolCall; call == nil || call.ID != "call_2::lookup" {
		t.Fatalf("reply tool call: %+v", call)
	}
}

func TestEncryptedCompactionRequiresOriginalRealm(t *testing.T) {
	for _, realm := range []string{"", "another-model"} {
		inner := &captureCompleter{}
		input := []provider.Message{{Role: provider.MessageRoleAssistant, Content: []provider.Content{
			provider.CompactionContent(provider.Compaction{Signature: provider.TagSignature("original", "blob")}),
		}}}
		var failure error
		for _, err := range ScopedTo(realm, inner).Complete(t.Context(), input, nil) {
			failure = err
		}
		if provider.KindFromError(failure) != provider.ErrorKindInvalidArgument || inner.messages != nil {
			t.Fatalf("realm %q accepted encrypted-only history: %v", realm, failure)
		}
	}
}

func TestStripOptionsDisablesCompactionWithoutReasoning(t *testing.T) {
	options := &provider.CompleteOptions{
		CompactionOptions: &provider.CompactionOptions{Threshold: 1000},
	}

	got := stripOptions(options)
	if got == options {
		t.Fatal("options must be copied before modification")
	}
	if got.CompactionOptions != nil {
		t.Fatal("compaction must be disabled")
	}
	if options.CompactionOptions == nil {
		t.Fatal("caller options must not be mutated")
	}
}

func TestScopedTagsAndResolves(t *testing.T) {
	inner := &captureCompleter{
		reply: &provider.Completion{
			Message: &provider.Message{
				Role: provider.MessageRoleAssistant,
				Content: []provider.Content{
					provider.ReasoningContent(provider.Reasoning{Content: provider.TextParts("thinking"), Signature: "SIG"}),
					provider.CompactionContent(provider.Compaction{ID: "cp", Signature: "BLOB"}),
					provider.TextContent("answer"),
				},
			},
		},
	}

	scoped := ScopedTo("claude-sonnet-4-6", inner)

	messages := []provider.Message{
		provider.UserMessage("hi"),
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{
			provider.ReasoningContent(provider.Reasoning{Content: provider.TextParts("own"), Signature: "@claude-sonnet-4-6:OWN"}),
			provider.ReasoningContent(provider.Reasoning{ID: "rs_1", Summary: provider.TextParts("foreign"), Signature: "@gpt-5.4:ENC"}),
			provider.ReasoningContent(provider.Reasoning{Redacted: true, Signature: "@gpt-5.4:RED"}),
			provider.ReasoningContent(provider.Reasoning{Content: provider.TextParts("legacy"), Signature: "RAW"}),
			provider.CompactionContent(provider.Compaction{Content: "summary", Signature: "@gpt-5.4:CMP"}),
			provider.ToolCallContent(provider.ToolCall{ID: "call_1::search::c2ln", Name: "search", Arguments: "{}"}),
		}},
		provider.ToolMessage("call_1::search::c2ln", "ok"),
	}

	options := &provider.CompleteOptions{
		ReasoningOptions:  &provider.ReasoningOptions{IncludeSignature: true},
		CompactionOptions: &provider.CompactionOptions{Threshold: 1000},
	}

	var out []*provider.Completion
	for completion, err := range scoped.Complete(context.Background(), messages, options) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, completion)
	}

	replayed := inner.messages[1].Content
	if len(replayed) != 5 {
		t.Fatalf("replayed contents: %+v", replayed)
	}
	if replayed[0].Reasoning.Signature != "OWN" {
		t.Errorf("own signature must be unwrapped: %q", replayed[0].Reasoning.Signature)
	}
	if replayed[1].Reasoning.Signature != "" || replayed[1].Reasoning.SummaryText() != "foreign" {
		t.Errorf("foreign signature must be stripped, text kept: %+v", replayed[1].Reasoning)
	}
	if replayed[2].Reasoning.Signature != "RAW" {
		t.Errorf("untagged signature must pass through: %q", replayed[2].Reasoning.Signature)
	}
	if replayed[3].Compaction.Signature != "" || replayed[3].Compaction.Content != "summary" {
		t.Errorf("foreign compaction keeps its summary only: %+v", replayed[3].Compaction)
	}
	if replayed[4].ToolCall.ID != "call_1::search::c2ln" {
		t.Errorf("scoped mode leaves tool ids alone: %q", replayed[4].ToolCall.ID)
	}

	if !inner.options.ReasoningOptions.IncludeSignature || inner.options.CompactionOptions == nil {
		t.Error("scoped mode must not touch options")
	}

	if messages[1].Content[0].Reasoning.Signature != "@claude-sonnet-4-6:OWN" {
		t.Error("input history was mutated")
	}

	reply := out[0].Message.Content
	if reply[0].Reasoning.Signature != "@claude-sonnet-4-6:SIG" {
		t.Errorf("emitted reasoning must be tagged: %q", reply[0].Reasoning.Signature)
	}
	if reply[1].Compaction.Signature != "@claude-sonnet-4-6:BLOB" {
		t.Errorf("emitted compaction must be tagged: %q", reply[1].Compaction.Signature)
	}
}

// A hosted search has no signature field on Messages or Responses, so its
// signatures travel in the ID and follow the same realm rules.
func TestHostedSearchSignaturesFollowTheRealm(t *testing.T) {
	signed := toolid.SearchID{ID: "call_1", Call: "call-signature", Result: "result-signature"}
	reply := &provider.Completion{Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: signed.Encode(), Kind: provider.ToolKindToolSearch}),
		provider.ToolResultContent(provider.ToolResult{ID: signed.Encode(), Kind: provider.ToolKindToolSearch}),
	}}}
	emit := func(c *Completer) provider.Message {
		var message provider.Message
		for completion, err := range c.Complete(t.Context(), nil, nil) {
			if err != nil {
				t.Fatal(err)
			}
			message = *completion.Message
		}
		if message.Content[0].ToolCall.ID != message.Content[1].ToolResult.ID {
			t.Fatalf("unpaired search: %+v", message.Content)
		}
		return message
	}

	tagged := emit(ScopedTo("gemini", &captureCompleter{reply: reply}))
	if id, ok := toolid.ParseSearchID(tagged.Content[0].ToolCall.ID); !ok || id.Realm != "gemini" || id.Call != signed.Call || id.Result != signed.Result {
		t.Fatalf("search ID not scoped to its realm: %+v", id)
	}
	if got := emit(FromCompleter(&captureCompleter{reply: reply})).Content[0].ToolCall.ID; got != "call_1" {
		t.Fatalf("strip mode emitted search signatures: %q", got)
	}

	for target, want := range map[string]string{"gemini": signed.Encode(), "other": "call_1", "": "call_1"} {
		inner := &captureCompleter{reply: &provider.Completion{}}
		for _, err := range ScopedTo(target, inner).Complete(t.Context(), []provider.Message{tagged}, nil) {
			if err != nil {
				t.Fatal(err)
			}
		}
		content := inner.messages[0].Content
		if content[0].ToolCall.ID != want || content[1].ToolResult.ID != want {
			t.Errorf("replay to %q: IDs %q and %q, want %q", target, content[0].ToolCall.ID, content[1].ToolResult.ID, want)
		}
	}
}
