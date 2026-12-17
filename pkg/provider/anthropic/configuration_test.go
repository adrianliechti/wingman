package anthropic

import (
	"encoding/json/v2"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestPerMessageEffortPreservesPosition(t *testing.T) {
	c, _ := NewCompleter("http://localhost", "claude-opus-5")
	input := []provider.Message{
		provider.SystemMessage("Stable instructions"),
		provider.UserMessage("Plan"),
		provider.AssistantMessage("Plan ready"),
		{Content: []provider.Content{provider.ConfigurationUpdateContent(provider.ConfigurationUpdate{ReasoningEffort: provider.EffortLow})}},
		provider.UserMessage("Summarize"),
	}
	request, err := c.convertMessageRequest(input, &provider.CompleteOptions{ReasoningOptions: &provider.ReasoningOptions{Effort: provider.EffortHigh}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	messages := body["messages"].([]any)
	update := messages[2].(map[string]any)
	if len(messages) != 4 || update["role"] != "system" || len(update["content"].([]any)) != 0 || update["output_config"].(map[string]any)["effort"] != "low" {
		t.Fatalf("lost effort position: %s", data)
	}
	if body["output_config"].(map[string]any)["effort"] != "high" {
		t.Fatal("changed prefix effort")
	}
	if len(request.Betas) != 1 || request.Betas[0] != "mid-conversation-output-config-2026-07-01" {
		t.Fatalf("missing beta: %v", request.Betas)
	}
	fallback, _ := NewCompleter("http://localhost", "claude-sonnet-4-6")
	body = requestBody(t, fallback, input, nil)
	if body["output_config"].(map[string]any)["effort"] != "low" || len(body["messages"].([]any)) != 3 {
		t.Fatalf("lost effort on a model without positional updates: %v", body)
	}
}

// TestPerMessageEffortBetweenTools verifies Claude Sonnet 5.5 keeps effort
// updates positional with adaptive thinking, but lowers them to the request
// under between_tools, which rejects a mid-conversation effort change.
func TestPerMessageEffortBetweenTools(t *testing.T) {
	c, _ := NewCompleter("http://localhost", "claude-sonnet-5-5")
	input := []provider.Message{
		provider.UserMessage("Plan"),
		provider.AssistantMessage("Plan ready"),
		{Content: []provider.Content{provider.ConfigurationUpdateContent(provider.ConfigurationUpdate{ReasoningEffort: provider.EffortLow})}},
		provider.UserMessage("Summarize"),
	}

	body := requestBody(t, c, input, &provider.CompleteOptions{ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeAdaptive, Effort: provider.EffortHigh}})
	if len(body["messages"].([]any)) != 4 || body["output_config"].(map[string]any)["effort"] != "high" {
		t.Fatalf("adaptive: lost effort position: %v", body)
	}

	body = requestBody(t, c, input, &provider.CompleteOptions{ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeDisabled, Effort: provider.EffortHigh}})
	if len(body["messages"].([]any)) != 3 || body["output_config"].(map[string]any)["effort"] != "low" {
		t.Fatalf("between_tools: effort update not lowered: %v", body)
	}
	if body["thinking"].(map[string]any)["type"] != "between_tools" {
		t.Fatalf("between_tools: got %v", body["thinking"])
	}
}

func TestHaiku55DisabledEffortUpdates(t *testing.T) {
	c, _ := NewCompleter("http://localhost", "claude-haiku-5-5")
	input := []provider.Message{
		provider.UserMessage("Plan"), provider.AssistantMessage("Ready"),
		{Content: []provider.Content{provider.ConfigurationUpdateContent(provider.ConfigurationUpdate{ReasoningEffort: provider.EffortLow})}},
		provider.UserMessage("Summarize"),
	}
	body := requestBody(t, c, input, &provider.CompleteOptions{ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeDisabled, Effort: provider.EffortHigh}})
	if len(body["messages"].([]any)) != 3 || body["output_config"].(map[string]any)["effort"] != "low" || body["thinking"].(map[string]any)["type"] != "disabled" {
		t.Fatalf("disabled thinking must lower effort updates: %v", body)
	}
}
