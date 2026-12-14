package responses

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestStreamingAccumulatorMergesUsage(t *testing.T) {
	acc := NewStreamingAccumulator(func(StreamEvent) error {
		return nil
	})

	err := acc.Add(provider.Completion{
		Usage: &provider.Usage{
			InputTokens:              100,
			CacheReadInputTokens:     80,
			CacheCreationInputTokens: 20,
		},
	})
	if err != nil {
		t.Fatalf("add first usage: %v", err)
	}

	err = acc.Add(provider.Completion{
		Usage: &provider.Usage{
			OutputTokens:         30,
			CacheReadInputTokens: 70,
		},
	})
	if err != nil {
		t.Fatalf("add second usage: %v", err)
	}

	usage := acc.Result().Usage
	if usage == nil {
		t.Fatal("expected usage")
	}
	if usage.InputTokens != 100 {
		t.Fatalf("expected input tokens 100, got %d", usage.InputTokens)
	}
	if usage.OutputTokens != 30 {
		t.Fatalf("expected output tokens 30, got %d", usage.OutputTokens)
	}
	if usage.CacheReadInputTokens != 80 {
		t.Fatalf("expected cache read input tokens 80, got %d", usage.CacheReadInputTokens)
	}
	if usage.CacheCreationInputTokens != 20 {
		t.Fatalf("expected cache creation input tokens 20, got %d", usage.CacheCreationInputTokens)
	}
}

func TestStreamingAccumulatorKeepsPartialCallOpenAcrossNativeItems(t *testing.T) {
	var events []StreamEvent
	acc := NewStreamingAccumulator(func(event StreamEvent) error {
		events = append(events, event)
		return nil
	})
	add := func(part provider.Content) {
		t.Helper()
		if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{part}}}); err != nil {
			t.Fatal(err)
		}
	}
	add(provider.ToolCallContent(provider.ToolCall{ID: "c1", Name: "lookup", Arguments: `{"city":`}))
	add(provider.Content{MessageID: "msg1", Text: "Working."})
	add(provider.ReasoningContent(provider.Reasoning{ID: "rs1", Signature: "signature"}))
	for _, event := range events {
		if event.Type == StreamEventFunctionCallArgumentsDone || event.Type == StreamEventFunctionCallDone {
			t.Fatal("native items closed a call with incomplete arguments")
		}
	}
	add(provider.ToolCallContent(provider.ToolCall{ID: "c1", Arguments: `"Zurich"}`}))
	if err := acc.Complete(); err != nil {
		t.Fatal(err)
	}
	done := 0
	for _, event := range events {
		if event.Type == StreamEventFunctionCallArgumentsDone {
			done++
			if event.Arguments != `{"city":"Zurich"}` {
				t.Fatalf("arguments = %q", event.Arguments)
			}
		}
	}
	if done != 1 {
		t.Fatalf("arguments.done emitted %d times", done)
	}
}

func TestAccumulatorsPreserveOptionalReasoningUsage(t *testing.T) {
	for _, kind := range []string{"completion", "stream"} {
		for _, tc := range []struct {
			name   string
			counts []*int
			want   *int
		}{
			{"unknown", []*int{nil, nil}, nil},
			{"measured zero", []*int{nil, new(0), nil}, new(0)},
			{"increasing", []*int{new(0), new(3), new(5)}, new(5)},
			{"missing or smaller later", []*int{new(3), nil, new(0), new(2)}, new(3)},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				var completion provider.CompletionAccumulator
				add := func(c provider.Completion) error { completion.Add(c); return nil }
				result := completion.Result
				if kind == "stream" {
					stream := NewStreamingAccumulator(func(StreamEvent) error { return nil })
					add, result = stream.Add, stream.Result
				}
				if err := add(provider.Completion{Reasoning: provider.ReasoningContextAllTurns}); err != nil {
					t.Fatal(err)
				}
				for _, count := range tc.counts {
					if err := add(provider.Completion{Usage: &provider.Usage{OutputTokens: 10, ReasoningTokens: count}}); err != nil {
						t.Fatal(err)
					}
				}
				// A caller can reuse the source value after Add; the accumulator
				// must own its copy of the measured count.
				for _, count := range tc.counts {
					if count != nil {
						*count = 99
					}
				}
				got := result()
				if got.Reasoning != provider.ReasoningContextAllTurns || got.Usage == nil || !reflect.DeepEqual(got.Usage.ReasoningTokens, tc.want) {
					t.Fatalf("result = %+v, usage = %+v, want count %v", got, got.Usage, tc.want)
				}
			})
		}
	}
}

// When two reasoning items stream through the accumulator (different IDs),
// each must produce its own reasoning_item.done event with its own
// encrypted_content — and Result() must report them as two separate
// Reasoning contents. Otherwise OpenAI rejects the next turn with
// "encrypted content for item rs_xxx could not be verified", because
// rs_1's ID would carry rs_2's encrypted_content.
func TestStreamingAccumulatorPreservesDistinctReasoningItems(t *testing.T) {
	type doneEvent struct {
		ID        string
		Text      string
		Summary   string
		Signature string
	}

	var doneEvents []doneEvent

	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		if e.Type == StreamEventReasoningItemDone {
			doneEvents = append(doneEvents, doneEvent{
				ID:        e.ReasoningID,
				Text:      e.ReasoningText,
				Summary:   e.ReasoningSummary,
				Signature: e.ReasoningSignature,
			})
		}
		return nil
	})

	addReasoning := func(r provider.Reasoning) {
		t.Helper()
		if err := acc.Add(provider.Completion{
			Message: &provider.Message{Content: []provider.Content{provider.ReasoningContent(r)}},
		}); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	// Item 1
	addReasoning(provider.Reasoning{ID: "rs_1", Content: provider.TextParts("thinking-1")})
	addReasoning(provider.Reasoning{ID: "rs_1", Summary: provider.TextParts("summary-1")})
	addReasoning(provider.Reasoning{ID: "rs_1", Signature: "ENC_1"})

	// Item 2 (different ID) — should close item 1 first
	addReasoning(provider.Reasoning{ID: "rs_2", Content: provider.TextParts("thinking-2")})
	addReasoning(provider.Reasoning{ID: "rs_2", Summary: provider.TextParts("summary-2")})
	addReasoning(provider.Reasoning{ID: "rs_2", Signature: "ENC_2"})

	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	if len(doneEvents) != 2 {
		t.Fatalf("expected 2 reasoning_item.done events, got %d: %+v", len(doneEvents), doneEvents)
	}
	if doneEvents[0].ID != "rs_1" || doneEvents[0].Signature != "ENC_1" {
		t.Errorf("done event 0: expected (rs_1, ENC_1), got (%s, %s)", doneEvents[0].ID, doneEvents[0].Signature)
	}
	if doneEvents[1].ID != "rs_2" || doneEvents[1].Signature != "ENC_2" {
		t.Errorf("done event 1: expected (rs_2, ENC_2), got (%s, %s)", doneEvents[1].ID, doneEvents[1].Signature)
	}

	result := acc.Result()
	var reasonings []provider.Reasoning
	for _, c := range result.Message.Content {
		if c.Reasoning != nil {
			reasonings = append(reasonings, *c.Reasoning)
		}
	}
	if len(reasonings) != 2 {
		t.Fatalf("expected 2 reasoning contents in Result(), got %d", len(reasonings))
	}
	if reasonings[0].ID != "rs_1" || reasonings[0].Signature != "ENC_1" {
		t.Errorf("result item 0: expected (rs_1, ENC_1), got (%s, %s)", reasonings[0].ID, reasonings[0].Signature)
	}
	if reasonings[1].ID != "rs_2" || reasonings[1].Signature != "ENC_2" {
		t.Errorf("result item 1: expected (rs_2, ENC_2), got (%s, %s)", reasonings[1].ID, reasonings[1].Signature)
	}
}

func TestStreamingAccumulatorStreamsAnswerWhileWaitingForCiphertext(t *testing.T) {
	for _, tc := range []struct {
		name, id, token string
	}{
		{"terminal snapshot", "rs_1", "late-token"},
		{"terminal without token", "rs_1", ""},
		{"anonymous reasoning", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var text string
			var done []string
			acc := NewStreamingAccumulator(func(e StreamEvent) error {
				switch e.Type {
				case StreamEventTextDelta:
					text += e.Delta
				case StreamEventReasoningItemDone:
					done = append(done, "reasoning:"+e.ReasoningSignature)
				case StreamEventOutputItemDone:
					done = append(done, "message")
				}
				return nil
			})
			for _, content := range []provider.Content{
				provider.ReasoningContent(provider.Reasoning{ID: tc.id, Summary: provider.TextParts("Plan")}),
				provider.TextContent("Answer"),
			} {
				if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{content}}}); err != nil {
					t.Fatal(err)
				}
			}
			if text != "Answer" || (len(done) == 0) != (tc.id != "") {
				t.Fatalf("before terminal: text %q, done %v", text, done)
			}
			if tc.token != "" {
				if err := acc.Add(provider.Completion{ReasoningSnapshots: provider.ReasoningSnapshots{tc.id: {Signature: tc.token}}}); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(done, []string{"reasoning:" + tc.token}) {
					t.Fatalf("replay token did not release item: done %v", done)
				}
			}
			if err := acc.Complete(); err != nil {
				t.Fatal(err)
			}
			if want := []string{"reasoning:" + tc.token, "message"}; !reflect.DeepEqual(done, want) {
				t.Fatalf("done %v, want %v", done, want)
			}
		})
	}
}

func TestStreamingAccumulatorRejectsDeltaForClosedReasoning(t *testing.T) {
	var ids []string
	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		if e.Type == StreamEventReasoningItemAdded {
			ids = append(ids, e.ReasoningID)
		}
		return nil
	})
	add := func(content provider.Content) error {
		return acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{content}}})
	}
	if err := add(provider.ReasoningContent(provider.Reasoning{ID: "rs_1"})); err != nil {
		t.Fatal(err)
	}
	if err := add(provider.TextContent("answer")); err != nil {
		t.Fatal(err)
	}
	if err := add(provider.ReasoningContent(provider.Reasoning{ID: "rs_1", Summary: provider.TextParts("late delta")})); err == nil {
		t.Fatal("accepted a reasoning delta after the item closed")
	}
	if len(ids) != 1 || ids[0] != "rs_1" {
		t.Errorf("reasoning items added = %v", ids)
	}
}

// A response cut short by max_tokens mid-arguments must not finalize the
// dangling tool call as completed with truncated JSON. It should be marked
// incomplete, and no function_call_arguments.done (which would assert the
// arguments are complete) should be emitted for it.
func TestStreamingAccumulatorFinalizesTruncatedToolCallAsIncomplete(t *testing.T) {
	var argsDoneSeen, doneSeen, doneIncomplete bool
	var doneArgs string

	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		switch e.Type {
		case StreamEventFunctionCallArgumentsDone:
			argsDoneSeen = true
		case StreamEventFunctionCallDone:
			doneSeen = true
			doneIncomplete = e.Incomplete
			doneArgs = e.Arguments
		}
		return nil
	})

	add := func(c provider.Completion) {
		t.Helper()
		if err := acc.Add(c); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "save_note"}),
	}}})
	// Partial, unparseable JSON fragment — the brace never closes.
	add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Arguments: `{"content":"abc`}),
	}}})
	// Upstream signals the turn was truncated by max_tokens.
	add(provider.Completion{Status: provider.CompletionStatusIncomplete})

	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	if !doneSeen {
		t.Fatal("expected a function_call.done event")
	}
	if !doneIncomplete {
		t.Fatal("expected the truncated tool call to be finalized as incomplete")
	}
	if argsDoneSeen {
		t.Fatal("did not expect function_call_arguments.done for a truncated tool call")
	}
	if doneArgs != `{"content":"abc` {
		t.Fatalf("expected partial arguments preserved on done event, got %q", doneArgs)
	}
}

// The normal path is unaffected: a fully-streamed tool call on a completed
// response gets arguments.done and a completed (not incomplete) item.
func TestStreamingAccumulatorFinalizesCompleteToolCallAsCompleted(t *testing.T) {
	var argsDoneSeen, doneIncomplete bool

	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		switch e.Type {
		case StreamEventFunctionCallArgumentsDone:
			argsDoneSeen = true
		case StreamEventFunctionCallDone:
			doneIncomplete = e.Incomplete
		}
		return nil
	})

	add := func(c provider.Completion) {
		t.Helper()
		if err := acc.Add(c); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "save_note"}),
	}}})
	add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Arguments: `{"content":"abc"}`}),
	}}})

	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	if !argsDoneSeen {
		t.Fatal("expected function_call_arguments.done for a complete tool call")
	}
	if doneIncomplete {
		t.Fatal("did not expect a complete tool call to be marked incomplete")
	}
}

// The pipeline is fragments-only: fragments pass through verbatim — even ones
// that coincidentally restate the accumulated prefix — and arguments.done
// matches what the deltas rebuild. Snapshot backends are normalized by the
// provider adapters before chunks reach this surface.
func TestStreamingAccumulatorPassesFragmentsThrough(t *testing.T) {
	var deltas []string
	var doneArgs string

	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		switch e.Type {
		case StreamEventFunctionCallArgumentsDelta:
			deltas = append(deltas, e.Delta)
		case StreamEventFunctionCallArgumentsDone:
			doneArgs = e.Arguments
		}
		return nil
	})

	add := func(c provider.Completion) {
		t.Helper()
		if err := acc.Add(c); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "get_data", Arguments: `{"a":`}),
	}}})
	add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Arguments: `{"a":1}}`}),
	}}})

	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	if doneArgs != `{"a":{"a":1}}` {
		t.Fatalf("arguments.done: got %q", doneArgs)
	}

	var rebuilt strings.Builder
	for _, d := range deltas {
		rebuilt.WriteString(d)
	}
	if rebuilt.String() != doneArgs {
		t.Fatalf("deltas rebuild %q, done says %q", rebuilt.String(), doneArgs)
	}
}

// A function call that streamed no argument bytes must deliver "{}" on both
// the delta stream and arguments.done — never an empty string.
func TestStreamingAccumulatorNormalizesEmptyArguments(t *testing.T) {
	var deltas []string
	var doneArgs, itemDoneArgs string

	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		switch e.Type {
		case StreamEventFunctionCallArgumentsDelta:
			deltas = append(deltas, e.Delta)
		case StreamEventFunctionCallArgumentsDone:
			doneArgs = e.Arguments
		case StreamEventFunctionCallDone:
			itemDoneArgs = e.Arguments
		}
		return nil
	})

	if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "get_time"}),
	}}}); err != nil {
		t.Fatalf("add: %v", err)
	}

	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	if doneArgs != "{}" {
		t.Fatalf("arguments.done: got %q, want {}", doneArgs)
	}
	if itemDoneArgs != "{}" {
		t.Fatalf("output_item.done: got %q, want {}", itemDoneArgs)
	}

	var rebuilt strings.Builder
	for _, d := range deltas {
		rebuilt.WriteString(d)
	}
	if rebuilt.String() != "{}" {
		t.Fatalf("deltas rebuild %q, want {}", rebuilt.String())
	}

	result := acc.Result()
	for _, c := range result.Message.Content {
		if c.ToolCall != nil && c.ToolCall.Arguments != "{}" {
			t.Fatalf("result arguments: got %q, want {}", c.ToolCall.Arguments)
		}
	}
}

// Custom (grammar) tools take free-form text where empty input is valid —
// no "{}" must be fabricated for them.
func TestStreamingAccumulatorKeepsEmptyCustomToolInput(t *testing.T) {
	var deltas []string

	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		if e.Type == StreamEventFunctionCallArgumentsDelta {
			deltas = append(deltas, e.Delta)
		}
		return nil
	})

	if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Kind: provider.ToolKindCustom, Name: "run_query"}),
	}}}); err != nil {
		t.Fatalf("add: %v", err)
	}

	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	if len(deltas) != 0 {
		t.Fatalf("expected no fabricated deltas for custom tool, got %v", deltas)
	}

	result := acc.Result()
	for _, c := range result.Message.Content {
		if c.ToolCall != nil {
			if c.ToolCall.Arguments != "" {
				t.Fatalf("custom input: got %q, want empty", c.ToolCall.Arguments)
			}
			if c.ToolCall.Kind != provider.ToolKindCustom {
				t.Fatalf("kind lost in result: %+v", c.ToolCall)
			}
		}
	}
}

func TestStreamingAccumulatorResultPreservesToolCallMetadata(t *testing.T) {
	acc := NewStreamingAccumulator(func(StreamEvent) error { return nil })

	if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "search", Namespace: "web", Arguments: `{"q":"x"}`}),
	}}}); err != nil {
		t.Fatalf("add: %v", err)
	}

	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	var call *provider.ToolCall
	for _, c := range acc.Result().Message.Content {
		if c.ToolCall != nil {
			call = c.ToolCall
		}
	}

	if call == nil {
		t.Fatal("expected tool call in result")
	}
	if call.Namespace != "web" {
		t.Fatalf("namespace: got %q, want web", call.Namespace)
	}
}

func TestStreamingAccumulatorPreservesAsync(t *testing.T) {
	var added, done StreamEvent
	acc := NewStreamingAccumulator(func(event StreamEvent) error {
		switch event.Type {
		case StreamEventFunctionCallAdded:
			added = event
		case StreamEventFunctionCallDone:
			done = event
		}
		return nil
	})

	if err := acc.Add(provider.Completion{Message: &provider.Message{
		Role: provider.MessageRoleAssistant,
		Content: []provider.Content{provider.ToolCallContent(provider.ToolCall{
			ID: "call_async", Async: true, Name: "lookup", Arguments: `{}`,
		})},
	}}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	if !added.ToolCallAsync || !done.ToolCallAsync {
		t.Fatalf("async metadata lost: added=%+v done=%+v", added, done)
	}
	calls := acc.Result().Message.ToolCalls()
	if len(calls) != 1 || !calls[0].Async {
		t.Fatalf("result async metadata lost: %+v", calls)
	}
}

func TestStreamingAccumulatorPreservesCompactionOrder(t *testing.T) {
	var events []StreamEvent

	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		events = append(events, e)
		return nil
	})

	add := func(contents ...provider.Content) {
		t.Helper()
		if err := acc.Add(provider.Completion{
			Message: &provider.Message{Content: contents},
		}); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	add(provider.CompactionContent(provider.Compaction{ID: "cmp_1", Signature: "ENC_1"}))
	add(provider.TextContent("4"))
	add(provider.CompactionContent(provider.Compaction{ID: "cmp_2", Signature: "ENC_2"}))

	if err := acc.Complete(); err != nil {
		t.Fatalf("complete: %v", err)
	}

	var compactionEvents []StreamEvent
	for _, event := range events {
		if event.Type == StreamEventCompactionItemDone {
			compactionEvents = append(compactionEvents, event)
		}
	}

	if len(compactionEvents) != 2 {
		t.Fatalf("expected 2 compaction done events, got %d: %+v", len(compactionEvents), compactionEvents)
	}
	if compactionEvents[0].CompactionID != "cmp_1" || compactionEvents[0].CompactionEncryptedContent != "ENC_1" {
		t.Fatalf("event 0: expected cmp_1, got %+v", compactionEvents[0])
	}
	if compactionEvents[1].CompactionID != "cmp_2" || compactionEvents[1].CompactionEncryptedContent != "ENC_2" {
		t.Fatalf("event 1: expected cmp_2, got %+v", compactionEvents[1])
	}

	contents := acc.Result().Message.Content
	if len(contents) != 3 {
		t.Fatalf("expected 3 content items, got %d: %+v", len(contents), contents)
	}
	if contents[0].Compaction == nil || contents[0].Compaction.ID != "cmp_1" {
		t.Fatalf("content 0: expected cmp_1, got %+v", contents[0])
	}
	if contents[1].Text != "4" {
		t.Fatalf("content 1: expected text, got %+v", contents[1])
	}
	if contents[2].Compaction == nil || contents[2].Compaction.ID != "cmp_2" {
		t.Fatalf("content 2: expected cmp_2, got %+v", contents[2])
	}
}

func TestStreamingAccumulatorDoesNotCloseIncompleteToolCall(t *testing.T) {
	type event struct {
		Type       StreamEventType
		ToolCallID string
	}

	var events []event

	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		switch e.Type {
		case StreamEventFunctionCallArgumentsDelta,
			StreamEventFunctionCallArgumentsDone,
			StreamEventFunctionCallDone:
			events = append(events, event{Type: e.Type, ToolCallID: e.ToolCallID})
		}
		return nil
	})

	for _, call := range []provider.ToolCall{
		{ID: "c1", Name: "shell_command", Arguments: `{"command":`},
		{ID: "c2", Name: "shell_command", Arguments: `{"command":"b"}`},
		{ID: "c1", Name: "shell_command", Arguments: `"a"}`},
	} {
		c := call
		if err := acc.Add(provider.Completion{
			Message: &provider.Message{
				Role:    provider.MessageRoleAssistant,
				Content: []provider.Content{provider.ToolCallContent(c)},
			},
		}); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}

	if err := acc.Complete(); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	c1DoneAt := -1
	c1LastDeltaAt := -1
	for i, e := range events {
		if e.ToolCallID != "c1" {
			continue
		}
		switch e.Type {
		case StreamEventFunctionCallArgumentsDelta:
			c1LastDeltaAt = i
		case StreamEventFunctionCallArgumentsDone:
			c1DoneAt = i
		}
	}

	if c1DoneAt == -1 {
		t.Fatalf("expected c1 arguments.done in %+v", events)
	}
	if c1LastDeltaAt > c1DoneAt {
		t.Fatalf("c1 received delta after arguments.done: %+v", events)
	}
}

func TestStreamingAccumulatorSeparatesRepeatedPhaseItems(t *testing.T) {
	var events []StreamEvent
	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		events = append(events, e)
		return nil
	})

	announced := 0
	announce := func(phase provider.MessagePhase) {
		announced++
		if err := acc.Add(provider.Completion{Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{{MessageID: fmt.Sprintf("msg_%d", announced), Phase: phase}}}}); err != nil {
			t.Fatal(err)
		}
	}
	add := func(c provider.Content) {
		if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{c}}}); err != nil {
			t.Fatal(err)
		}
	}

	announce(provider.MessagePhaseCommentary)
	add(provider.TextContent("Searching Zurich."))
	add(provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "search", Arguments: "{}"}))
	announce(provider.MessagePhaseCommentary)
	add(provider.TextContent("Searching Geneva."))
	announce(provider.MessagePhaseFinalAnswer)
	add(provider.TextContent("Zurich: 452,421"))

	if err := acc.Complete(); err != nil {
		t.Fatal(err)
	}

	streamed := map[int]string{}
	var items []string
	var phases []provider.MessagePhase

	for _, e := range events {
		switch e.Type {
		case StreamEventTextDelta:
			streamed[e.MessageIndex] += e.Delta
		case StreamEventOutputItemAdded:
			items = append(items, "message")
			phases = append(phases, e.MessagePhase)
		case StreamEventFunctionCallAdded:
			items = append(items, "function_call")
		}
	}

	if got, want := strings.Join(items, ","), "message,function_call,message,message"; got != want {
		t.Fatalf("item order = %s, want %s", got, want)
	}

	if len(phases) != 3 || phases[0] != provider.MessagePhaseCommentary || phases[1] != provider.MessagePhaseCommentary || phases[2] != provider.MessagePhaseFinalAnswer {
		t.Fatalf("phases = %v", phases)
	}

	parts := acc.Result().Message.SplitMessages()
	if len(parts) != 3 {
		t.Fatalf("snapshot has %d messages, want 3", len(parts))
	}

	for i, part := range parts {
		if streamed[i] != part.Text() {
			t.Fatalf("message %d streamed %q but snapshot says %q", i, streamed[i], part.Text())
		}
	}
}

func TestStreamingAccumulatorFilteredItemStatus(t *testing.T) {
	for _, content := range []provider.Content{
		provider.TextContent("I cannot help with that."),
		provider.ReasoningContent(provider.Reasoning{ID: "rs_1", Content: provider.TextParts("checking")}),
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "example", Arguments: `{}`}),
	} {
		var done []StreamEvent
		acc := NewStreamingAccumulator(func(e StreamEvent) error {
			switch e.Type {
			case StreamEventOutputItemDone, StreamEventReasoningItemDone, StreamEventFunctionCallDone:
				done = append(done, e)
			}
			return nil
		})
		if err := acc.Add(provider.Completion{Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{content}}}); err != nil {
			t.Fatal(err)
		}
		if err := acc.Add(provider.Completion{Status: provider.CompletionStatusRefused}); err != nil {
			t.Fatal(err)
		}
		if err := acc.Complete(); err != nil {
			t.Fatal(err)
		}
		if len(done) != 1 || !done[0].Incomplete {
			t.Errorf("filtered item must be incomplete in its done event as well as the final response: %+v", done)
		}
	}
}

// A native item that streams text and then a refusal stays one message item
// with both parts, under its native ID; the snapshot agrees with the stream.
func TestAccumulatorsKeepTextAndRefusalInOneItem(t *testing.T) {
	var plain provider.CompletionAccumulator
	var ids messageIDs
	var addedIDs []string
	streamed := NewStreamingAccumulator(func(e StreamEvent) error {
		if e.Type == StreamEventOutputItemAdded {
			addedIDs = append(addedIDs, ids.get(e.MessageIndex, e.MessageID))
		}
		return nil
	})
	add := func(part provider.Content) {
		t.Helper()
		chunk := provider.Completion{Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{part}}}
		plain.Add(chunk)
		if err := streamed.Add(chunk); err != nil {
			t.Fatal(err)
		}
	}
	add(provider.Content{MessageID: "msg_1", Phase: provider.MessagePhaseFinalAnswer})
	add(provider.Content{MessageID: "msg_1", Text: "partial"})
	add(provider.Content{MessageID: "msg_1", Refusal: "cannot continue"})
	if err := streamed.Complete(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(addedIDs, []string{"msg_1"}) {
		t.Fatalf("mixed parts opened extra items: %v", addedIDs)
	}
	outputs := responseOutputs(streamed.Result().Message, &ids, "completed", responseOutputOptions{})
	if len(outputs) != 1 || outputs[0].OutputMessage == nil || outputs[0].OutputMessage.ID != "msg_1" {
		t.Fatalf("outputs = %+v, want one message item with the native ID", outputs)
	}
	for name, result := range map[string]*provider.Completion{"plain": plain.Result(), "streamed": streamed.Result()} {
		items := result.Message.SplitMessages()
		if len(items) != 1 || items[0].Phase != provider.MessagePhaseFinalAnswer || items[0].Text() != "partial" || items[0].Refusal() != "cannot continue" {
			t.Errorf("%s items = %+v, want one item holding both parts", name, items)
		}
		if text := result.Text(); text != "" {
			t.Errorf("%s final text = %q, want none for a refused item", name, text)
		}
	}
}

func TestStreamingAccumulatorSnapshotPreservesMixedItemOrder(t *testing.T) {
	var added []string
	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		var kind string
		switch e.Type {
		case StreamEventOutputItemAdded:
			kind = "message"
		case StreamEventReasoningItemAdded:
			kind = "reasoning"
		case StreamEventCompactionItemAdded:
			kind = "compaction"
		case StreamEventFunctionCallAdded:
			kind = "function_call"
		}
		if kind != "" {
			if e.OutputIndex != len(added) {
				t.Fatalf("%s output_index = %d, want %d", kind, e.OutputIndex, len(added))
			}
			added = append(added, kind)
		}
		return nil
	})
	for _, part := range []provider.Content{
		provider.CompactionContent(provider.Compaction{ID: "cmp_1", Signature: "CMP_1"}),
		provider.ReasoningContent(provider.Reasoning{ID: "rs_1", Summary: provider.TextParts("start"), Signature: "SIG_1"}),
		{MessageID: "msg_1", Text: "first"},
		provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "search", Arguments: "{}"}),
		{MessageID: "msg_2", Text: "second"},
		{MessageID: "msg_3"}, // Flush the withheld second message before reasoning resumes.
		provider.ReasoningContent(provider.Reasoning{ID: "rs_2", Summary: provider.TextParts("resume"), Signature: "SIG_2"}),
		provider.ToolCallContent(provider.ToolCall{ID: "call_2", Name: "search", Arguments: "{}"}),
		{MessageID: "msg_3", Text: "third"},
	} {
		if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{part}}}); err != nil {
			t.Fatal(err)
		}
	}

	want := "compaction,reasoning,message,function_call,message,reasoning,function_call,message"
	checkSnapshot := func() {
		t.Helper()
		output := responseOutputs(acc.Result().Message, new(messageIDs), "completed", responseOutputOptions{IncludeReasoningParts: true})
		var kinds []string
		for _, item := range output {
			kinds = append(kinds, string(item.Type))
		}
		if got := strings.Join(kinds, ","); got != want {
			t.Fatalf("snapshot order = %s, want %s", got, want)
		}
	}
	checkSnapshot() // Partial results must still include the withheld third message.
	if err := acc.Complete(); err != nil {
		t.Fatal(err)
	}
	checkSnapshot()
	if got := strings.Join(added, ","); got != want {
		t.Fatalf("streamed order = %s, want %s", got, want)
	}
}

// Chat-completion tool parsers (vLLM's qwen3_coder among them) emit the newline
// after a tool call as a trailing content delta. The message item was already
// closed when the call started, so every item reported done must reappear
// unchanged in the final snapshot, as Responses clients verify.
func TestStreamingAccumulatorTrailingTextAfterClosedMessage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		trailing string
		items    int
	}{
		{name: "whitespace is dropped", trailing: "\n", items: 2},
		{name: "text starts a new item", trailing: "\nDone.", items: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ids messageIDs
			var streamed []string
			acc := NewStreamingAccumulator(func(e StreamEvent) error {
				switch e.Type {
				case StreamEventOutputItemDone:
					streamed = append(streamed, "message:"+ids.get(e.MessageIndex, e.MessageID)+":"+e.Text)
				case StreamEventFunctionCallDone:
					streamed = append(streamed, "function_call:fc_"+e.ToolCallID+":"+e.Arguments)
				}
				return nil
			})
			for _, part := range []provider.Content{
				{Text: "Hello.\n"},
				provider.ToolCallContent(provider.ToolCall{ID: "call_1", Name: "search", Arguments: "{}"}),
				{Text: tc.trailing},
			} {
				if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{part}}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := acc.Complete(); err != nil {
				t.Fatal(err)
			}

			var final []string
			for _, item := range responseOutputs(acc.Result().Message, &ids, "completed", responseOutputOptions{}) {
				switch item.Type {
				case ResponseOutputTypeMessage:
					final = append(final, "message:"+item.OutputMessage.ID+":"+item.OutputMessage.Contents[0].Text)
				case ResponseOutputTypeFunctionCall:
					final = append(final, "function_call:"+item.FunctionCallOutputItem.ID+":"+item.FunctionCallOutputItem.Arguments)
				}
			}
			if len(final) != tc.items {
				t.Fatalf("final items = %d, want %d: %q", len(final), tc.items, final)
			}
			if got, want := strings.Join(final, "\n"), strings.Join(streamed, "\n"); got != want {
				t.Fatalf("final items:\n%s\nwant streamed done items:\n%s", got, want)
			}
		})
	}
}

func TestStreamingAccumulatorTruncatedCustomJSONIsIncomplete(t *testing.T) {
	var incomplete bool
	acc := NewStreamingAccumulator(func(e StreamEvent) error {
		switch e.Type {
		case StreamEventFunctionCallArgumentsDone:
			t.Error("unfinished custom text marked done")
		case StreamEventFunctionCallDone:
			incomplete = e.Incomplete
		}
		return nil
	})
	call := provider.ToolCall{ID: "call_1", Name: "write", Kind: provider.ToolKindCustom, Arguments: "123"}
	if err := acc.Add(provider.Completion{Message: &provider.Message{Content: []provider.Content{provider.ToolCallContent(call)}}, Status: provider.CompletionStatusIncomplete}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Complete(); err != nil {
		t.Fatal(err)
	}
	if !incomplete {
		t.Error("a JSON number does not prove a custom input is complete")
	}
}
