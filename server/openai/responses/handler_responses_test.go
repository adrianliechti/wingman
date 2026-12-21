package responses

import (
	"encoding/json/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestInputPreservesSignedToolTimeline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    []string
	}{
		{
			name: "reasoning between calls",
			payload: `[
				{"type":"reasoning","encrypted_content":"sig1"},
				{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
				{"type":"reasoning","encrypted_content":"sig2"},
				{"type":"function_call","call_id":"c2","name":"lookup","arguments":"{}"},
				{"type":"function_call_output","call_id":"c1","output":"ok"},
				{"type":"function_call_output","call_id":"c2","output":"ok"}
			]`,
			want: []string{"sig1", "c1", "sig2", "c2", "result:c1", "result:c2"},
		},
		{
			name: "message after call",
			payload: `[
				{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
				{"type":"reasoning","encrypted_content":"sig1"},
				{"type":"message","role":"assistant","content":"working"},
				{"type":"function_call_output","call_id":"c1","output":"ok"}
			]`,
			want: []string{"c1", "sig1", "working", "result:c1"},
		},
		{
			name: "message between calls",
			payload: `[
				{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},
				{"type":"message","role":"assistant","content":"working"},
				{"type":"function_call","call_id":"c2","name":"lookup","arguments":"{}"}
			]`,
			want: []string{"c1", "working", "c2"},
		},
		{
			name: "reasoning after result",
			payload: `[
				{"type":"function_call_output","call_id":"c1","output":"ok"},
				{"type":"reasoning","encrypted_content":"sig1"}
			]`,
			want: []string{"result:c1", "sig1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input ResponsesInput
			if err := json.Unmarshal([]byte(tc.payload), &input); err != nil {
				t.Fatal(err)
			}
			messages, err := toMessages(input.Items, "")
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, message := range messages {
				for _, content := range message.Content {
					switch {
					case content.Reasoning != nil:
						got = append(got, content.Reasoning.Signature)
					case content.ToolCall != nil:
						got = append(got, content.ToolCall.ID)
					case content.ToolResult != nil:
						got = append(got, "result:"+content.ToolResult.ID)
					default:
						got = append(got, content.Text)
					}
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("timeline = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResponseUsageIncludesCachedTokens(t *testing.T) {
	usage := responseUsage(&provider.Usage{
		InputTokens:          100,
		OutputTokens:         20,
		CacheReadInputTokens: 80,
	})

	if usage == nil {
		t.Fatal("expected usage")
	}
	if usage.InputTokensDetails == nil {
		t.Fatal("expected input token details")
	}
	if usage.InputTokensDetails.CachedTokens != 80 {
		t.Fatalf("expected cached tokens 80, got %d", usage.InputTokensDetails.CachedTokens)
	}
	if usage.TotalTokens != 120 {
		t.Fatalf("expected total tokens 120, got %d", usage.TotalTokens)
	}
}

func TestReasoningRequestedByEncryptedContentInclude(t *testing.T) {
	req := ResponsesRequest{
		Include: []string{"reasoning.encrypted_content"},
	}

	if !reasoningPartsRequested(req) {
		t.Fatal("expected encrypted_content include to request reasoning output")
	}
}

func TestAstraInputPreservesPhaseAsyncAndConfigurationUpdate(t *testing.T) {
	payload := `[
		{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"working"}]},
		{"type":"compaction_trigger"},
		{"type":"configuration_update","reasoning":{"effort":"high"}},
		{"type":"function_call","call_id":"call_fn","name":"lookup","arguments":"{}","async":true},
		{"type":"custom_tool_call","call_id":"call_custom","name":"query","input":"select 1","async":true}
	]`

	var input ResponsesInput
	if err := json.Unmarshal([]byte(payload), &input); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(input.Items) != 5 || input.Items[2].InputConfigurationUpdate == nil {
		t.Fatalf("configuration_update not decoded: %+v", input.Items)
	}

	messages, err := toMessages(input.Items, "")
	if err != nil {
		t.Fatalf("toMessages: %v", err)
	}
	if len(messages) != 4 {
		t.Fatalf("message count = %d, want 4: %+v", len(messages), messages)
	}
	if messages[0].Phase != provider.MessagePhaseCommentary {
		t.Fatalf("phase = %q, want commentary", messages[0].Phase)
	}
	if !messages[1].Content[0].CompactionTrigger {
		t.Fatalf("compaction trigger lost: %+v", messages[1])
	}
	update := messages[2].Content[0].ConfigurationUpdate
	if update == nil || update.ReasoningEffort != provider.EffortHigh {
		t.Fatalf("configuration update lost: %+v", messages[2])
	}
	calls := messages[3].ToolCalls()
	if len(calls) != 2 || !calls[0].Async || !calls[1].Async {
		t.Fatalf("async tool calls lost: %+v", calls)
	}
}

func TestConfigurationUpdateValidation(t *testing.T) {
	update := InputItem{
		Type: InputItemTypeConfigurationUpdate,
		InputConfigurationUpdate: &InputConfigurationUpdate{
			Reasoning: ConfigurationUpdateReasoning{Effort: ReasoningEffortHigh},
		},
	}

	if err := validateConfigurationUpdates(ResponsesRequest{Input: ResponsesInput{Items: []InputItem{update}}}); err != nil {
		t.Fatalf("valid update rejected: %v", err)
	}
	if err := validateConfigurationUpdates(ResponsesRequest{Truncation: "auto", Input: ResponsesInput{Items: []InputItem{update}}}); err == nil {
		t.Fatal("expected automatic truncation conflict")
	}
	if err := validateConfigurationUpdates(ResponsesRequest{Input: ResponsesInput{Items: []InputItem{update, update}}}); err == nil {
		t.Fatal("expected adjacent update conflict")
	}
	threshold := int64(1000)
	if err := validateConfigurationUpdates(ResponsesRequest{
		Input:             ResponsesInput{Items: []InputItem{update}},
		ContextManagement: []ContextManagementConfig{{Type: "compaction", CompactThreshold: &threshold}},
	}); err == nil {
		t.Fatal("expected automatic compaction conflict")
	}
}

func TestResponseOutputsPreservePhaseAndAsync(t *testing.T) {
	outputs := responseOutputs(&provider.Message{
		Role:  provider.MessageRoleAssistant,
		Phase: provider.MessagePhaseCommentary,
		Content: []provider.Content{
			provider.TextContent("working"),
			provider.ToolCallContent(provider.ToolCall{ID: "call_1", Async: true, Name: "lookup", Arguments: `{}`}),
		},
	}, new(messageIDs), "completed", responseOutputOptions{})

	if len(outputs) != 2 || outputs[0].OutputMessage == nil || outputs[0].OutputMessage.Phase != "commentary" {
		t.Fatalf("phase lost: %+v", outputs)
	}
	data, err := json.Marshal(outputs[1])
	if err != nil {
		t.Fatalf("marshal tool output: %v", err)
	}
	var call map[string]any
	if err := json.Unmarshal(data, &call); err != nil {
		t.Fatalf("unmarshal tool output: %v", err)
	}
	if call["async"] != true {
		t.Fatalf("async lost: %s", data)
	}
}

func TestResponseOutputsReasoningKeepsEmptySummaryArray(t *testing.T) {
	outputs := responseOutputs(&provider.Message{
		Content: []provider.Content{
			provider.ReasoningContent(provider.Reasoning{
				ID:        "rs_1",
				Signature: "ENC_1",
			}),
		},
	}, new(messageIDs), "completed", responseOutputOptions{IncludeReasoningParts: true})

	if len(outputs) != 1 {
		t.Fatalf("expected 1 output, got %d", len(outputs))
	}

	data, err := json.Marshal(outputs[0])
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}

	summary, ok := got["summary"].([]any)
	if !ok {
		t.Fatalf("expected summary array in %s", string(data))
	}
	if len(summary) != 0 {
		t.Fatalf("expected empty summary array, got %v", summary)
	}
	if got["encrypted_content"] != "ENC_1" {
		t.Fatalf("expected encrypted_content ENC_1, got %v", got["encrypted_content"])
	}
}

func TestFunctionCallOutputAcceptsStringAndArray(t *testing.T) {
	cases := []struct {
		name      string
		payload   string
		wantTexts []string
	}{
		{
			name:      "string normalized to single output_text",
			payload:   `[{"type":"function_call_output","call_id":"c1","output":"hello"}]`,
			wantTexts: []string{"hello"},
		},
		{
			name:      "array of output_text parts",
			payload:   `[{"type":"function_call_output","call_id":"c1","output":[{"type":"output_text","text":"hello"},{"type":"output_text","text":" world"}]}]`,
			wantTexts: []string{"hello", " world"},
		},
		{
			name:      "empty array",
			payload:   `[{"type":"function_call_output","call_id":"c1","output":[]}]`,
			wantTexts: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var input ResponsesInput
			if err := json.Unmarshal([]byte(tc.payload), &input); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(input.Items) != 1 {
				t.Fatalf("expected 1 item, got %d", len(input.Items))
			}
			fco := input.Items[0].InputFunctionCallOutput
			if fco == nil || fco.CallID != "c1" {
				t.Fatalf("unexpected item: %+v", input.Items[0])
			}
			if len(fco.Output) != len(tc.wantTexts) {
				t.Fatalf("expected %d parts, got %d", len(tc.wantTexts), len(fco.Output))
			}
			for i, want := range tc.wantTexts {
				if fco.Output[i].Text != want {
					t.Fatalf("part %d: expected %q, got %q", i, want, fco.Output[i].Text)
				}
			}
		})
	}
}

func TestFunctionCallOutputPreservesImagePart(t *testing.T) {
	// 1x1 transparent PNG
	pngDataURL := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="

	payload := `[{"type":"function_call_output","call_id":"c1","output":[` +
		`{"type":"output_text","text":"see image"},` +
		`{"type":"input_image","image_url":"` + pngDataURL + `"}` +
		`]}]`

	var input ResponsesInput
	if err := json.Unmarshal([]byte(payload), &input); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	messages, err := toMessages(input.Items, "")
	if err != nil {
		t.Fatalf("toMessages: %v", err)
	}
	if len(messages) != 1 || len(messages[0].Content) != 1 {
		t.Fatalf("expected 1 message with 1 content, got %+v", messages)
	}

	tr := messages[0].Content[0].ToolResult
	if tr == nil || tr.ID != "c1" {
		t.Fatalf("expected ToolResult c1, got %+v", messages[0].Content[0])
	}
	if len(tr.Parts) != 2 {
		t.Fatalf("expected 2 parts, got %d: %+v", len(tr.Parts), tr.Parts)
	}
	if tr.Parts[0].Text != "see image" {
		t.Fatalf("part 0: expected text 'see image', got %q", tr.Parts[0].Text)
	}
	if tr.Parts[1].File == nil || tr.Parts[1].File.ContentType != "image/png" {
		t.Fatalf("part 1: expected image/png file, got %+v", tr.Parts[1])
	}
}

func TestComputerCallOutputExtractsScreenshot(t *testing.T) {
	pngDataURL := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="

	payload := `[{"type":"computer_call_output","call_id":"c3","output":{"type":"computer_screenshot","detail":"original","image_url":"` + pngDataURL + `"}}]`

	var input ResponsesInput
	if err := json.Unmarshal([]byte(payload), &input); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	messages, err := toMessages(input.Items, "")
	if err != nil {
		t.Fatalf("toMessages: %v", err)
	}
	if len(messages) != 1 || len(messages[0].Content) != 1 {
		t.Fatalf("expected 1 message with 1 content, got %+v", messages)
	}

	tr := messages[0].Content[0].ToolResult
	if tr == nil || tr.ID != "c3" {
		t.Fatalf("expected ToolResult c3, got %+v", messages[0].Content[0])
	}
	if len(tr.Parts) != 1 || tr.Parts[0].File == nil {
		t.Fatalf("expected one file part, got %+v", tr.Parts)
	}
	if tr.Parts[0].File.ContentType != "image/png" {
		t.Fatalf("expected image/png, got %q", tr.Parts[0].File.ContentType)
	}
	if got := tr.Parts[0].File.ImageDetail; got != provider.ImageDetailOriginal {
		t.Fatalf("screenshot detail = %q, want original", got)
	}
}

func TestComputerScreenshotDetail(t *testing.T) {
	output := map[string]any{"type": "computer_screenshot", "image_url": "data:image/png;base64,aGk="}
	parts, err := computerOutputParts(output)
	if err != nil || len(parts) != 1 || parts[0].File == nil || parts[0].File.ImageDetail != provider.ImageDetailDefault {
		t.Fatalf("omitted detail: %+v, %v", parts, err)
	}
	output["detail"] = "invalid"
	if _, err := computerOutputParts(output); err == nil {
		t.Fatal("accepted invalid screenshot detail")
	}
}

func TestApplyPatchCallOutputAcceptsArray(t *testing.T) {
	payload := `[{"type":"apply_patch_call_output","call_id":"c2","status":"completed","output":[{"type":"output_text","text":"ok"}]}]`

	var input ResponsesInput
	if err := json.Unmarshal([]byte(payload), &input); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(input.Items) != 1 || input.Items[0].InputApplyPatchCallOutput == nil {
		t.Fatalf("expected one apply_patch_call_output item, got %+v", input.Items)
	}
	got := input.Items[0].InputApplyPatchCallOutput
	if got.CallID != "c2" || got.Status != "completed" {
		t.Fatalf("unexpected item fields: %+v", got)
	}
	if len(got.Output) != 1 || got.Output[0].Text != "ok" {
		t.Fatalf("expected one output_text part, got %+v", got.Output)
	}
}

func TestApplyPatchCallOutputPreservesFailure(t *testing.T) {
	payload := `[{"type":"apply_patch_call_output","call_id":"c2","status":"failed","output":"file not found"}]`

	var input ResponsesInput
	if err := json.Unmarshal([]byte(payload), &input); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	messages, err := toMessages(input.Items, "")
	if err != nil {
		t.Fatalf("toMessages: %v", err)
	}
	if len(messages) != 1 || len(messages[0].Content) != 1 {
		t.Fatalf("expected one tool result, got %+v", messages)
	}

	result := messages[0].Content[0].ToolResult
	if result == nil || result.Status != provider.ToolResultFailed {
		t.Fatalf("expected failed tool result, got %+v", result)
	}
	if len(result.Parts) != 1 || result.Parts[0].Text != "file not found" {
		t.Fatalf("unexpected failure output: %+v", result.Parts)
	}
}

func TestResponseOutputsPreservesCompactionOrder(t *testing.T) {
	outputs := responseOutputs(&provider.Message{
		Content: []provider.Content{
			provider.CompactionContent(provider.Compaction{ID: "cmp_1", Signature: "ENC_1"}),
			provider.TextContent("4"),
			provider.CompactionContent(provider.Compaction{ID: "cmp_2", Signature: "ENC_2"}),
		},
	}, new(messageIDs), "completed", responseOutputOptions{})

	if len(outputs) != 3 {
		t.Fatalf("expected 3 outputs, got %d", len(outputs))
	}

	if outputs[0].Type != ResponseOutputTypeCompaction || outputs[0].CompactionOutputItem.ID != "cmp_1" {
		t.Fatalf("output 0: expected cmp_1, got %+v", outputs[0])
	}
	if outputs[1].Type != ResponseOutputTypeMessage || outputs[1].OutputMessage.Contents[0].Text != "4" {
		t.Fatalf("output 1: expected message text, got %+v", outputs[1])
	}
	if outputs[2].Type != ResponseOutputTypeCompaction || outputs[2].CompactionOutputItem.ID != "cmp_2" {
		t.Fatalf("output 2: expected cmp_2, got %+v", outputs[2])
	}
}

func TestStreamEventsIncludeCustomToolKind(t *testing.T) {
	var events []StreamEvent
	acc := NewStreamingAccumulator(func(event StreamEvent) error {
		events = append(events, event)
		return nil
	})
	if err := acc.Add(provider.Completion{
		Message: &provider.Message{
			Role: provider.MessageRoleAssistant,
			Content: []provider.Content{
				provider.ToolCallContent(provider.ToolCall{
					ID:        "call_custom",
					Kind:      provider.ToolKindCustom,
					Name:      "exec_sql",
					Arguments: "SELECT 1;",
				}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Complete(); err != nil {
		t.Fatal(err)
	}

	opts := responseOutputOptions{}
	for _, event := range events {
		switch event.Type {
		case StreamEventFunctionCallAdded, StreamEventFunctionCallArgumentsDelta, StreamEventFunctionCallArgumentsDone, StreamEventFunctionCallDone:
			if got := opts.kind(event.ToolCallKind, event.ToolCallName, event.ToolCallNamespace); got != provider.ToolKindCustom {
				t.Fatalf("%s resolved kind = %q, want %q", event.Type, got, provider.ToolKindCustom)
			}
		}
	}
}

func TestToolChoiceAllowedToolsDefaultMode(t *testing.T) {
	var tc ToolChoice
	if err := json.Unmarshal([]byte(`{"type":"allowed_tools","tools":[{"type":"function","name":"get_weather"}]}`), &tc); err != nil {
		t.Fatal(err)
	}
	if tc.Mode != ToolChoiceModeAuto {
		t.Fatalf("Mode = %q, want %q", tc.Mode, ToolChoiceModeAuto)
	}
	opts := toToolOptions(&tc)
	if opts == nil || opts.Choice != provider.ToolChoiceAuto || len(opts.Allowed) != 1 || opts.Allowed[0] != "get_weather" {
		t.Fatalf("toToolOptions = %+v", opts)
	}
}

// A single tool_choice accepts these client tools, so allowed_tools does too.
func TestToolChoiceAllowedClientTools(t *testing.T) {
	var tc ToolChoice
	if err := json.Unmarshal([]byte(`{"type":"allowed_tools","mode":"required","tools":[{"type":"shell"},{"type":"apply_patch"},{"type":"computer"},{"type":"custom","name":"exec_sql"},{"type":"function","name":"get_weather"}]}`), &tc); err != nil {
		t.Fatal(err)
	}
	opts := toToolOptions(&tc)
	if opts.Choice != provider.ToolChoiceAny || !slices.Equal(opts.Allowed, []string{"shell", "apply_patch", "computer", "exec_sql", "get_weather"}) {
		t.Fatalf("toToolOptions = %+v", opts)
	}
	for _, invalid := range []string{`{"type":"allowed_tools","tools":[{"type":"custom"}]}`, `{"type":"allowed_tools","tools":[{"type":"file_search"}]}`} {
		if err := json.Unmarshal([]byte(invalid), &tc); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
}

func TestClientToolNamesAreScoped(t *testing.T) {
	opts := responseOutputOptions{Tools: []Tool{
		{Type: ToolTypeNamespace, Name: "other", Tools: []Tool{{Type: ToolTypeCustom, Name: "shell"}, {Type: ToolTypeFunction, Name: "apply_patch"}}},
		{Type: ToolTypeShell}, {Type: ToolTypeApplyPatch},
		{Type: ToolTypeFunction, Name: "local_shell"}, {Type: ToolTypeFunction, Name: "bash"},
		{Type: ToolTypeFunction, Name: "str_replace_based_edit_tool"},
	}}
	for _, tc := range []struct {
		name, namespace string
		want            provider.ToolKind
	}{
		{"shell", "", provider.ToolKindShell}, {"apply_patch", "", provider.ToolKindTextEditor},
		{"shell", "other", provider.ToolKindCustom}, {"apply_patch", "other", provider.ToolKindFunction},
		{"local_shell", "", provider.ToolKindFunction}, {"bash", "", provider.ToolKindFunction},
		{"str_replace_based_edit_tool", "", provider.ToolKindFunction},
	} {
		if got := opts.kind(provider.ToolKindFunction, tc.name, tc.namespace); got != tc.want {
			t.Errorf("%q/%q got %q want %q", tc.namespace, tc.name, got, tc.want)
		}
	}
}
