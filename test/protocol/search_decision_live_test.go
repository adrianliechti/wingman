package protocol_test

import (
	"bytes"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/pkg/provider/openai"
)

// Use a query with no matching tokens. Only the decider can promote the
// relevant function. The two generation rounds must account for their own
// usage separately from the decision model.
func TestLiveSearchDecision(t *testing.T) {
	referenceLive(t, "GEMINI_API_KEY", "OPENAI_API_KEY")
	backends := []liveBackend{{name: "gemini", protocol: "interactions", model: liveGeminiModel}}
	cfg := configureReferenceBackends(t, backends)
	decisions := &nativeCapture{}
	decider, err := openai.NewDecider("https://api.openai.com/v1", "gpt-6-luna", openai.WithToken(os.Getenv("OPENAI_API_KEY")), openai.WithClient(&http.Client{Transport: decisions, Timeout: 60 * time.Second}), openai.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	cfg.RegisterDecider("default-ranking-model", decider)
	local := configuredGateway(t, cfg)
	local.Client().Timeout = 120 * time.Second
	tool := func(name, description string) any {
		return map[string]any{"type": "function", "name": name, "description": description, "defer_loading": true, "parameters": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}}
	}
	body := map[string]any{"model": "gemini", "input": `Call search_tools once with exactly {"query":"precipitation"}. Then call the returned function with no arguments.`,
		"tools": []any{map[string]any{"type": "tool_search"}, tool("quotes", "Get equity prices."), tool("weather", "Forecast rain and snow.")}}
	status, _, raw := post(t, local, "/v1/responses", body)
	requireStatus(t, status, 200, raw)
	decision := decisions.only(t)
	requireStatus(t, decision.status, 200, decision.body)
	if bytes.Contains(decision.requestBody, []byte("search_tools")) || bytes.Contains(decision.requestBody, []byte("parameters")) {
		t.Fatal("decision exposed the full prompt or schemas")
	}
	if !bytes.Contains(decision.requestBody, []byte("precipitation")) {
		t.Fatal("missing decision query")
	}
	result := object(t, raw)
	items := result["output"].([]any)
	var found, called bool
	for _, item := range items {
		switch at(item, "type") {
		case "tool_search_output":
			found = at(item, "tools", 0, "name") == "weather" && len(at(item, "tools").([]any)) == 1
		case "function_call":
			called = at(item, "name") == "weather"
		}
	}
	if !found || !called {
		t.Fatalf("semantic discovery failed, found=%t called=%t", found, called)
	}
	generation := backends[0].capture
	generation.mu.Lock()
	defer generation.mu.Unlock()
	if len(generation.responses) != 2 {
		t.Fatalf("generation requests = %d", len(generation.responses))
	}
	var input, output, reasoning int
	for i, r := range generation.responses {
		requireStatus(t, r.status, 200, r.body)
		wire := string(r.requestBody)
		if strings.Contains(wire, "quotes") || strings.Contains(wire, "defer_loading") || strings.Contains(wire, "weather") != (i == 1) {
			t.Fatalf("unexpected catalog on round %d", i)
		}
		round := readReference(t, "interactions", strings.Contains(r.contentType, "text/event-stream"), r.body)
		input += round.input
		output += round.output
		reasoning += round.reasoning
	}
	got := readReference(t, "responses", false, raw)
	t.Logf("Gemini rounds vs gateway input/output/reasoning %d/%d/%d vs %d/%d/%d", input, output, reasoning, got.input, got.output, got.reasoning)
	if got.input != input || got.output != output || got.reasoning != reasoning {
		t.Fatal("incorrect combined usage")
	}
}
