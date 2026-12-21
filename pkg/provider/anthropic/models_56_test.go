package anthropic

import (
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// Opus and Sonnet 5.6 always think: a request to turn thinking off keeps
// adaptive thinking at the requested effort, never "disabled" or
// "between_tools", and forced tool choice is rejected like on 5.5.
func TestModels56ThinkingPolicy(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5-6", "claude-opus-5-6"} {
		t.Run(model, func(t *testing.T) {
			c, _ := NewCompleter("http://localhost", model)
			input := []provider.Message{provider.UserMessage("Hi")}
			body := requestBody(t, c, input, nil)
			if body["thinking"] != nil || body["output_config"] != nil || body["max_tokens"] != float64(128000) {
				t.Fatalf("changed model defaults: %v", body)
			}

			body = requestBody(t, c, input, &provider.CompleteOptions{ReasoningOptions: &provider.ReasoningOptions{Type: provider.ReasoningTypeDisabled, Effort: provider.EffortMax}})
			effort := body["output_config"].(map[string]any)["effort"]
			if body["thinking"] != nil || effort != "max" {
				t.Fatalf("thinking must stay on at the requested effort: %v", body)
			}

			if _, err := c.convertMessageRequest(input, &provider.CompleteOptions{
				Tools:       []provider.Tool{{Name: "lookup", Parameters: map[string]any{"type": "object"}}},
				ToolOptions: &provider.ToolOptions{Choice: provider.ToolChoiceAny},
			}); err == nil {
				t.Fatal("forced tool choice must be rejected")
			}
		})
	}
}
