package openai

import (
	"encoding/json/v2"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func responsesRequestBody(t *testing.T, responder *Responder, messages []provider.Message, options *provider.CompleteOptions) map[string]any {
	t.Helper()

	req, err := responder.convertResponsesRequest(messages, options)
	if err != nil {
		t.Fatalf("convertResponsesRequest: %v", err)
	}

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	return body
}

func requestTools(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()

	raw, _ := body["tools"].([]any)

	var tools []map[string]any
	for _, item := range raw {
		tools = append(tools, item.(map[string]any))
	}
	return tools
}

// TestResponderRequest_CompactionTrigger verifies an immediate-compaction
// request appends the compaction_trigger input item.
func TestResponderRequest_CompactionTrigger(t *testing.T) {
	responder, _ := NewResponder("https://api.openai.com/v1/", "gpt-test")

	options := &provider.CompleteOptions{
		CompactionOptions: &provider.CompactionOptions{Trigger: true},
	}

	body := responsesRequestBody(t, responder, []provider.Message{provider.UserMessage("hi")}, options)

	items, _ := body["input"].([]any)
	if len(items) == 0 {
		t.Fatal("input is empty")
	}

	last := items[len(items)-1].(map[string]any)
	if last["type"] != "compaction_trigger" {
		t.Fatalf("last input item = %+v, want compaction_trigger", last)
	}
}
