package bedrock

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
)

// Claude 4.5 on Converse answers status error with an image with HTTP 400:
// "all content must be type `text` if `is_error` is true" (checked 2026-12).
func TestFailedToolResultImageMovesFailureToText(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	var sent string
	client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(r.Body)
		sent = string(data)
		return nil, errors.New("captured")
	})}
	c := &Completer{
		Config: &Config{model: "eu.anthropic.claude-haiku-4-5-20251001-v1:0"},
		client: bedrockruntime.New(bedrockruntime.Options{
			Region:           "us-east-1",
			Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
			HTTPClient:       client,
			BaseEndpoint:     aws.String("http://bedrock.test"),
			RetryMaxAttempts: 1,
		}),
	}
	png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	messages := []provider.Message{
		provider.UserMessage("Take a screenshot."),
		{Role: provider.MessageRoleAssistant, Content: []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "t1", Name: "computer", Arguments: `{"action":"screenshot"}`})}},
		{Role: provider.MessageRoleUser, Content: []provider.Content{provider.ToolResultContent(provider.ToolResult{ID: "t1", Status: provider.ToolResultFailed, Parts: []provider.Part{{File: &provider.File{Content: png, ContentType: "image/png"}}}})}},
	}
	options := &provider.CompleteOptions{Tools: []provider.Tool{{Name: "computer", Parameters: map[string]any{"type": "object"}}}}
	for range c.Complete(t.Context(), messages, options) {
	}
	if !strings.Contains(sent, `"status":"success"`) || strings.Contains(sent, `"status":"error"`) || !strings.Contains(sent, `Tool execution failed.`) || !strings.Contains(sent, `"image"`) {
		t.Fatalf("unexpected tool result: %s", sent)
	}
}
