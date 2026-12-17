package openai

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/jsonutil"
	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestRequestSchemasPreserveNumbers(t *testing.T) {
	const values = `[9007199254740993,1.234567890123456789,1e400,null]`
	var schema map[string]any
	if err := jsonutil.Unmarshal([]byte(`{"type":"object","properties":{"id":{"enum":`+values+`}}}`), &schema); err != nil {
		t.Fatal(err)
	}
	options := &provider.CompleteOptions{
		Tools: []provider.Tool{
			{Name: "lookup", Parameters: schema},
			{Name: "tool_search", Parameters: map[string]any{"type": "object", "properties": map[string]any{"maximum": jsonutil.Number("10"), "enum": []any{jsonutil.Number("1"), jsonutil.Number("2")}}}},
		},
		Schema: &provider.Schema{Properties: schema},
	}
	c, _ := NewCompleter("http://localhost", "test")
	chat, err := c.convertCompletionRequest(nil, &provider.CompleteOptions{Tools: options.Tools[:1], Schema: options.Schema})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := NewResponder("http://localhost", "test")
	response, err := r.convertResponsesRequest(nil, options)
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []any{chat, response} {
		data, err := json.Marshal(request, json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(data), values) != 2 {
			t.Fatalf("schema numbers changed: %s", data)
		}
	}
	responseData, err := json.Marshal(response, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(responseData), `"maximum":10`) || !strings.Contains(string(responseData), `"enum":[1,2]`) {
		t.Fatalf("tool_search schema numbers encoded as strings: %s", responseData)
	}
}
