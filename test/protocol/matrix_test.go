package protocol_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/router"
)

func eachClient(t *testing.T, run func(*testing.T, protocol, bool)) {
	t.Helper()
	for _, stream := range []bool{false, true} {
		for _, p := range protocols(stream) {
			t.Run(fmt.Sprintf("%s/stream=%t", p.name, stream), func(t *testing.T) { run(t, p, stream) })
		}
	}
}

func matrixPost(t *testing.T, local *httptest.Server, p protocol, stream bool) []byte {
	t.Helper()
	status, h, raw := post(t, local, p.path, p.body)
	requireStatus(t, status, 200, raw)
	if stream {
		requireType(t, h, "text/event-stream")
	} else {
		requireType(t, h, "application/json")
	}
	return raw
}

func checkAnswer(t *testing.T, p protocol, stream bool, raw []byte) {
	t.Helper()
	if stream {
		checkStream(t, p.name, "stop", raw)
	} else {
		checkCompletion(t, p.name, "stop", object(t, raw))
	}
}

func TestProviderMatrix(t *testing.T) {
	for _, b := range matrixTargets {
		t.Run(b.name, func(t *testing.T) {
			eachClient(t, func(t *testing.T, p protocol, stream bool) {
				up := scripted(t, b, "text")
				local := matrixGateway(t, []provider.Completer{up})
				addImage(p)
				setMatrixTokenLimit(p)
				checkAnswer(t, p, stream, matrixPost(t, local, p, stream))
				body := up.body(t)
				checkImage(t, b, body)
				checkMatrixTokenLimit(t, b, body)

				up = scripted(t, b, "schema")
				local = matrixGateway(t, []provider.Completer{up})
				requestSchema(p)
				got := readReference(t, p.name, stream, matrixPost(t, local, p, stream))
				if !got.done || got.finish != "end_turn" || got.text != matrixJSON || got.input != 5 || got.output != 7 {
					t.Fatalf("structured answer changed: %+v", got)
				}
				checkSchema(t, b, up.body(t))
			})
		})
	}
}

// Use the same limit for offline requests and paid samples so regressions in
// the upstream budget are caught without spending any tokens.
func setMatrixTokenLimit(p protocol) {
	const limit = 512
	switch p.name {
	case "chat":
		p.body["max_completion_tokens"] = limit
	case "responses":
		p.body["max_output_tokens"] = limit
	case "anthropic":
		p.body["max_tokens"] = limit
	case "gemini":
		p.body["generationConfig"] = map[string]any{"maxOutputTokens": limit}
	}
}

func checkMatrixTokenLimit(t *testing.T, b matrixTarget, body map[string]any) {
	t.Helper()
	var limit any
	switch b.wire {
	case "responses":
		limit = body["max_output_tokens"]
	case "anthropic", "chat":
		limit = body["max_tokens"]
	case "interactions":
		limit = at(body, "generation_config", "max_output_tokens")
	case "converse":
		limit = at(body, "inferenceConfig", "maxTokens")
	}
	equal(t, "output token limit", limit, float64(512))
}

const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func addImage(p protocol) {
	url := "data:image/png;base64," + tinyPNG
	text := map[string]any{"type": "text", "text": "hello"}
	var image any
	switch p.name {
	case "chat":
		image = map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}
	case "responses":
		text["type"] = "input_text"
		image = map[string]any{"type": "input_image", "image_url": url}
	case "anthropic":
		image = map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": tinyPNG}}
	case "gemini":
		image = map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": tinyPNG}}
		p.body["contents"] = []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hello"}, image}}}
		return
	}
	field := "messages"
	if p.name == "responses" {
		field = "input"
	}
	p.body[field] = []any{map[string]any{"role": "user", "content": []any{text, image}}}
}

func checkImage(t *testing.T, b matrixTarget, body map[string]any) {
	t.Helper()
	field := "messages"
	if b.wire == "responses" || b.wire == "interactions" {
		field = "input"
	}
	parts := at(body, field, 0, "content")
	equal(t, "user text", at(parts, 0, "text"), "hello")
	image := at(parts, 1)
	var data any
	want := tinyPNG
	switch b.wire {
	case "responses":
		data = at(image, "image_url")
		want = "data:image/png;base64," + want
	case "chat":
		data = at(image, "image_url", "url")
		want = "data:image/png;base64," + want
	case "anthropic":
		data = at(image, "source", "data")
	case "interactions":
		data = at(image, "data")
	case "converse":
		data = at(image, "image", "source", "bytes")
	}
	equal(t, "image bytes", data, want)
}

func requestSchema(p protocol) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"code": map[string]any{"type": "string"}}, "required": []string{"code"}, "additionalProperties": false}
	format := map[string]any{"name": "response", "strict": true, "schema": schema}
	switch p.name {
	case "chat":
		p.body["response_format"] = map[string]any{"type": "json_schema", "json_schema": format}
	case "responses":
		format["type"] = "json_schema"
		p.body["text"] = map[string]any{"format": format}
	case "anthropic":
		p.body["output_config"] = map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema}}
	case "gemini":
		p.body["generationConfig"] = map[string]any{"responseMimeType": "application/json", "responseJsonSchema": schema}
	}
}

func checkSchema(t *testing.T, b matrixTarget, body map[string]any) {
	t.Helper()
	var schema any
	switch b.wire {
	case "responses":
		schema = at(body, "text", "format", "schema")
	case "chat":
		schema = at(body, "response_format", "json_schema", "schema")
	case "anthropic":
		schema = at(body, "output_config", "format", "schema")
	case "interactions":
		schema = at(body, "response_format", "schema")
	case "converse":
		// Sonnet 5.5 on Converse uses an emulated schema tool.
		tool := at(body, "toolConfig", "tools", 0, "toolSpec")
		equal(t, "schema tool name", at(tool, "name"), "response")
		schema = at(tool, "inputSchema", "json")
	}
	equal(t, "schema", at(schema, "properties", "code", "type"), "string")
	equal(t, "required", at(schema, "required", 0), "code")
}

func TestToolContinuity(t *testing.T) {
	for _, from := range matrixTargets {
		for _, to := range matrixTargets {
			if from.name == to.name {
				continue
			}
			t.Run(from.name+"/to-"+to.name, func(t *testing.T) {
				eachClient(t, func(t *testing.T, p protocol, stream bool) {
					first, second := scripted(t, from, "tool"), scripted(t, to, "text")
					local := matrixGateway(t, []provider.Completer{first, second})
					addWeatherTool(p)
					raw := matrixPost(t, local, p, stream)
					calls := readToolCalls(t, p.name, stream, raw)
					equal(t, "calls", len(calls), 1)
					equal(t, "name", calls[0].name, "weather")
					equal(t, "original ID", calls[0].id, "call_zurich")
					equal(t, "city", object(t, []byte(calls[0].arguments))["city"], "Zürich")
					checkDeclaration(t, from, first.body(t))
					appendToolResults(t, &p, calls)
					checkAnswer(t, p, stream, matrixPost(t, local, p, stream))
					checkDeclaration(t, to, second.body(t))
					checkToolHistory(t, to, second.body(t))
				})
			})
		}
	}
}

func checkDeclaration(t *testing.T, b matrixTarget, body map[string]any) {
	t.Helper()
	tool := at(body, "tools", 0)
	schema := "parameters"
	switch b.wire {
	case "chat":
		tool = at(tool, "function")
	case "anthropic":
		schema = "input_schema"
	case "converse":
		tool = at(body, "toolConfig", "tools", 0, "toolSpec")
		schema = "inputSchema"
	}
	equal(t, "declared function", at(tool, "name"), "weather")
	params := at(tool, schema)
	if b.wire == "converse" {
		params = at(params, "json")
	}
	equal(t, "declared city", at(params, "properties", "city", "type"), "string")
}

func checkToolHistory(t *testing.T, b matrixTarget, body map[string]any) {
	t.Helper()
	var id, resultID, name, args, result any
	switch b.wire {
	case "responses", "interactions":
		items, _ := body["input"].([]any)
		for _, item := range items {
			switch at(item, "type") {
			case "function_call":
				id, name, args = at(item, "call_id"), at(item, "name"), at(item, "arguments")
				if b.wire == "interactions" {
					id = at(item, "id")
				}
			case "function_call_output":
				resultID, result = at(item, "call_id"), at(item, "output")
			case "function_result":
				resultID, result = at(item, "call_id"), at(item, "result")
			}
		}
	case "chat":
		call := at(body, "messages", 1, "tool_calls", 0)
		id, name, args = at(call, "id"), at(call, "function", "name"), at(call, "function", "arguments")
		resultID, result = at(body, "messages", 2, "tool_call_id"), at(body, "messages", 2, "content")
	case "anthropic", "converse":
		call := at(body, "messages", 1, "content", 0)
		output := at(body, "messages", 2, "content", 0)
		if b.wire == "converse" {
			call, output = at(call, "toolUse"), at(output, "toolResult")
			id, resultID = at(call, "toolUseId"), at(output, "toolUseId")
		} else {
			id, resultID = at(call, "id"), at(output, "tool_use_id")
		}
		name, args, result = at(call, "name"), at(call, "input"), at(output, "content")
	}
	equal(t, "replayed call ID", id, "call_zurich")
	equal(t, "replayed result ID", resultID, id)
	equal(t, "replayed name", name, "weather")
	if raw, ok := args.(string); ok {
		args = object(t, []byte(raw))
	}
	equal(t, "replayed arguments", at(args, "city"), "Zürich")
	data, err := json.Marshal(result)
	if err != nil || !bytes.Contains(data, []byte("zurich-result")) {
		t.Fatalf("missing tool result: %v (%v)", result, err)
	}
}

// A failure before any stream content must use the client's HTTP error
// format even if the application asked for a stream.
func TestProviderErrors(t *testing.T) {
	for _, tc := range []struct {
		scenario, upstream        string
		status                    int
		openai, anthropic, gemini string
	}{
		{"rate-limit", "anthropic", 429, "rate_limit_exceeded", "rate_limit_error", "RESOURCE_EXHAUSTED"},
		{"unavailable", "gemini", 503, "service_unavailable_error", "overloaded_error", "UNAVAILABLE"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			eachClient(t, func(t *testing.T, p protocol, _ bool) {
				up := scripted(t, target(tc.upstream), tc.scenario)
				local := matrixGateway(t, []provider.Completer{up})
				status, headers, raw := post(t, local, p.path, p.body)
				up.body(t)
				want, field, kind := tc.status, "type", tc.openai
				switch p.name {
				case "anthropic":
					kind = tc.anthropic
					if want == 503 {
						want = 529
					}
				case "gemini":
					field, kind = "status", tc.gemini
				}
				requireStatus(t, status, want, raw)
				requireType(t, headers, "application/json")
				body := object(t, raw)
				equal(t, "client error category", at(body, "error", field), kind)
				if textValue(at(body, "error", "message")) == "" {
					t.Fatal("missing error message")
				}
			})
		})
	}
}

func TestProviderFailover(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"rate-limit", "anthropic", "gemini"},
		{"unavailable", "gemini", "bedrock"},
		{"timeout", "openai-responses", "xai"},
		{"interrupted", "openai-responses", "anthropic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachClient(t, func(t *testing.T, p protocol, stream bool) {
				first := scripted(t, target(tc.from), tc.name)
				backup := scripted(t, target(tc.to), "text")
				var opts []router.Option
				if tc.name == "timeout" {
					opts = append(opts, router.WithFirstTokenTimeout(100*time.Millisecond))
				}
				local := matrixGateway(t, []provider.Completer{first, backup}, opts...)
				status, _, raw := post(t, local, p.path, p.body)
				first.body(t)
				if tc.name != "interrupted" {
					requireStatus(t, status, 200, raw)
					backup.body(t)
					checkAnswer(t, p, stream, raw)
					return
				}
				if backup.request.Load() != nil {
					t.Fatal("switched after visible content")
				}
				if !stream {
					if status < 500 || at(object(t, raw), "error", "message") == nil {
						t.Fatalf("expected upstream failure, got %d %s", status, raw)
					}
					return
				}
				requireStatus(t, status, 200, raw)
				if !strings.Contains(string(raw), answer) {
					t.Fatalf("missing partial content: %s", raw)
				}
				checkFailedStream(t, p.name, raw)
			})
		})
	}
}

// Continue with the actual assistant items returned by Wingman. In particular,
// do not strip reasoning or replace the attachment with a text description.
func appendTurn(p protocol, response map[string]any, prompt string) {
	user := map[string]any{"role": "user", "content": prompt}
	switch p.name {
	case "chat":
		p.body["messages"] = append(p.body["messages"].([]any), at(response, "choices", 0, "message"), user)
	case "anthropic":
		p.body["messages"] = append(p.body["messages"].([]any), map[string]any{"role": "assistant", "content": response["content"]}, user)
	case "responses":
		items := append(p.body["input"].([]any), response["output"].([]any)...)
		p.body["input"] = append(items, user)
	case "gemini":
		p.body["contents"] = append(p.body["contents"].([]any), at(response, "candidates", 0, "content"), map[string]any{"role": "user", "parts": []any{map[string]any{"text": prompt}}})
	}
}

func TestConversationContinuity(t *testing.T) {
	for _, p := range protocols(false) {
		t.Run(p.name, func(t *testing.T) {
			first := scripted(t, target("anthropic"), "thinking")
			second := scripted(t, target("gemini"), "second")
			third := scripted(t, target("openai-responses"), "text")
			origin := scripted(t, target("anthropic"), "text")
			local := matrixGateway(t, []provider.Completer{first, second, third, origin})
			addImage(p)
			raw := matrixPost(t, local, p, false)
			if p.name == "anthropic" && !bytes.Contains(raw, []byte("CLAUDE_PRIVATE_STATE")) {
				t.Fatalf("missing original thinking signature: %s", raw)
			}
			equal(t, "first turn", readReference(t, p.name, false, raw).text, answer)
			appendTurn(p, object(t, raw), "FOLLOW_UP")
			raw = matrixPost(t, local, p, false)
			equal(t, "second turn", readReference(t, p.name, false, raw).text, "SECOND_TURN")
			appendTurn(p, object(t, raw), "RECALL")
			raw = matrixPost(t, local, p, false)
			checkAnswer(t, p, false, raw)
			if p.name == "anthropic" {
				// The same application can return to Claude with the original signature.
				appendTurn(p, object(t, raw), "BACK_TO_CLAUDE")
				checkAnswer(t, p, false, matrixPost(t, local, p, false))
				thinking := at(origin.body(t), "messages", 1, "content", 0)
				equal(t, "original thinking", at(thinking, "thinking"), "A short plan")
				equal(t, "unwrapped signature", at(thinking, "signature"), "CLAUDE_PRIVATE_STATE")
			}
			for _, backend := range []struct {
				up   *exchange
				name string
				want []string
			}{
				{second, "gemini", []string{answer, "FOLLOW_UP"}},
				{third, "openai-responses", []string{answer, "FOLLOW_UP", "SECOND_TURN", "RECALL"}},
			} {
				checkImage(t, target(backend.name), backend.up.body(t))
				wire := string(*backend.up.request.Load())
				if strings.Contains(wire, "CLAUDE_PRIVATE_STATE") {
					t.Errorf("sent foreign reasoning signature to %s", backend.name)
				}
				for _, value := range backend.want {
					var found bool
					_, wire, found = strings.Cut(wire, value)
					if !found {
						t.Fatalf("%s lost or reordered %q in %s", backend.name, value, *backend.up.request.Load())
					}
				}
			}
		})
	}
}

func TestCompactionContinuity(t *testing.T) {
	for _, p := range protocols(false) {
		if p.name != "responses" && p.name != "anthropic" {
			continue
		}
		t.Run(p.name, func(t *testing.T) {
			// Distinct routes can recover from a model-specific rejection.
			// Only the original member may see this encrypted-only history.
			other := scripted(t, target("gemini"), "text")
			origin := scripted(t, target("anthropic"), "text")
			local := matrixGateway(t, []provider.Completer{other, origin}, router.WithDistinctMembers())
			cp := map[string]any{"type": "compaction", "encrypted_content": "@anthropic:OPAQUE_HISTORY"}
			if p.name == "responses" {
				p.body["input"] = []any{cp, map[string]any{"role": "user", "content": "Recall"}}
			} else {
				p.body["messages"] = []any{map[string]any{"role": "assistant", "content": []any{cp}}, map[string]any{"role": "user", "content": "Recall"}}
			}
			checkAnswer(t, p, false, matrixPost(t, local, p, false))
			if other.request.Load() != nil {
				t.Fatal("incompatible member received encrypted history")
			}
			body := origin.body(t)
			equal(t, "compaction on original model", at(body, "messages", 0, "content", 0, "encrypted_content"), "OPAQUE_HISTORY")
		})
	}
}
