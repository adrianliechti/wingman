package protocol_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/adapter/signatures"
	"github.com/adrianliechti/wingman/pkg/provider/anthropic"
	"github.com/adrianliechti/wingman/pkg/provider/google"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/pkg/provider/xai"
	"github.com/adrianliechti/wingman/pkg/router"
	"github.com/adrianliechti/wingman/pkg/router/roundrobin"
)

func mockClient(f func(string, string) (string, string)) *http.Client {
	return &http.Client{Transport: upstreamTransport(func(r *http.Request) (*http.Response, error) {
		var data []byte
		var err error
		if r.Body != nil {
			data, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			r.Body.Close()
		}
		mime, s := f(r.URL.Path, string(data))
		return &http.Response{Status: "200 OK", StatusCode: 200, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(strings.NewReader(s)), Request: r}, nil
	})}
}

func completeRequest(t *testing.T, c provider.Completer, path, body string) (int, []byte) {
	t.Helper()
	cfg := &config.Config{Policy: noop.New()}
	cfg.RegisterCompleter("route", c)
	local := configuredGateway(t, cfg)
	code, _, raw := request(t, local, "POST", path, "application/json", strings.NewReader(body))
	return code, raw
}

const chatReply = `data: {"id":"chat1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"BACKUP_TEXT"},"finish_reason":"stop"}]}

data: [DONE]

`

const claudeReply = `event: message_start
data: {"type":"message_start","message":{"id":"msg1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6"}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"count\":42}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}

event: message_stop
data: {"type":"message_stop"}

`

func TestGeminiTerminalFailover(t *testing.T) {
	for _, end := range []string{"failed", "cancelled", "completed"} {
		for _, stream := range []bool{false, true} {
			for _, p := range protocols(stream) {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", end, p.name, stream), func(t *testing.T) {
					client := mockClient(func(path, body string) (string, string) {
						if strings.Contains(path, "interactions") {
							return "text/event-stream", `data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"gemini-4-carbon","status":"in_progress"}}

data: {"event_type":"interaction.completed","interaction":{"id":"i1","model":"gemini-4-carbon","status":"` + end + `"}}

`
						}
						return "text/event-stream", chatReply
					})
					primary, _ := google.NewCompleter("gemini-4-carbon", google.WithToken("test"), google.WithClient(client))
					backup, _ := openai.NewCompleter("https://mock.invalid", "gpt-4o", openai.WithToken("test"), openai.WithClient(client))
					route, err := roundrobin.NewCompleter([]provider.Completer{primary}, router.WithFallback(backup))
					if err != nil {
						t.Fatal(err)
					}
					cfg := &config.Config{Policy: noop.New()}
					cfg.RegisterCompleter("contract-model", route)
					code, _, raw := post(t, configuredGateway(t, cfg), p.path, p.body)
					requireStatus(t, code, 200, raw)
					equal(t, "fallback", bytes.Contains(raw, []byte("BACKUP_TEXT")), end != "completed")
				})
			}
		}
	}
}

func TestInvalidModalityResults(t *testing.T) {
	client := mockClient(func(path, body string) (string, string) {
		if !strings.Contains(path, "batchEmbed") {
			t.Errorf("unexpected request to %s", path)
		}
		return "application/json", `{"embeddings":[{"values":[0.1,0.2]}]}`
	})
	cfg := &config.Config{Policy: noop.New()}
	s, _ := google.NewSynthesizer("gemini-2.5-flash-preview-tts", google.WithToken("test"), google.WithClient(client))
	e, _ := google.NewEmbedder("gemini-embedding-001", google.WithToken("test"), google.WithClient(client))
	cfg.RegisterSynthesizer("speech", s)
	cfg.RegisterEmbedder("embedding", e)
	local := configuredGateway(t, cfg)
	code, _, raw := post(t, local, "/v1/audio/speech", map[string]any{"model": "speech", "voice": "alloy", "input": "test", "response_format": "mp3"})
	requireStatus(t, code, 400, raw)
	code, _, raw = post(t, local, "/v1/embeddings", map[string]any{"model": "embedding", "input": []string{"one", "two"}})
	requireStatus(t, code, 502, raw)
}

func TestResponsesContracts(t *testing.T) {
	const allow = `{"model":"route","input":"hi","tools":[{"type":"function","name":"read","parameters":{"type":"object"}},{"type":"function","name":"write","parameters":{"type":"object"}}],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"read"}]}}`
	const schema = `{"model":"route","input":"return JSON","stream":%t,"text":{"format":{"name":"json_object","type":"json_schema","strict":true,"schema":{"type":"object","properties":{"count":{"type":"integer","maximum":%d}},"required":["count"],"additionalProperties":false}}}}`
	var wire atomic.Value
	client := mockClient(func(path, body string) (string, string) {
		wire.Store(body)
		if strings.Contains(path, "messages") {
			return "text/event-stream", claudeReply
		}
		if strings.Contains(body, "response_format") {
			return "text/event-stream", strings.Replace(chatReply, "BACKUP_TEXT", `{\"count\":3}`, 1)
		}
		return "text/event-stream", `data: {"id":"chat1","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"one","type":"function","function":{"name":"write","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`
	})
	chat, _ := openai.NewCompleter("https://mock.invalid", "gpt-4o", openai.WithToken("test"), openai.WithClient(client))
	claude, _ := anthropic.NewCompleter("https://mock.invalid", "claude-sonnet-4-6", anthropic.WithToken("test"), anthropic.WithClient(client))
	for _, c := range []provider.Completer{claude, chat} {
		code, raw := completeRequest(t, c, "/v1/responses", allow)
		body := wire.Load().(string)
		if strings.Contains(body, `"write"`) || !strings.Contains(body, `"read"`) {
			t.Fatalf("wrong tool declarations for %T: %s", c, body)
		}
		if c == chat {
			requireStatus(t, code, 502, raw)
			if bytes.Contains(raw, []byte(`"name":"write"`)) {
				t.Fatalf("disallowed call escaped: %s", raw)
			}
		} else {
			requireStatus(t, code, 200, raw)
		}
	}
	for _, stream := range []bool{false, true} {
		code, raw := completeRequest(t, claude, "/v1/responses", fmt.Sprintf(schema, stream, 5))
		if stream {
			requireStatus(t, code, 200, raw)
			if !bytes.Contains(raw, []byte("response.failed")) {
				t.Fatalf("expected a failed stream: %s", raw)
			}
		} else {
			requireStatus(t, code, 502, raw)
		}
		if bytes.Contains(raw, []byte(`count\":42`)) {
			t.Fatalf("invalid JSON escaped: %s", raw)
		}
		code, raw = completeRequest(t, claude, "/v1/responses", fmt.Sprintf(schema, stream, 50))
		requireStatus(t, code, 200, raw)
		if !bytes.Contains(raw, []byte(`count\":42`)) {
			t.Fatalf("lost valid JSON: %s", raw)
		}
	}
	route, err := roundrobin.NewCompleter([]provider.Completer{claude}, router.WithFallback(chat))
	if err != nil {
		t.Fatal(err)
	}
	code, raw := completeRequest(t, route, "/v1/responses", fmt.Sprintf(schema, true, 5))
	requireStatus(t, code, 200, raw)
	if bytes.Contains(raw, []byte(`count\":42`)) || !bytes.Contains(raw, []byte(`count\":3`)) || !bytes.Contains(raw, []byte("response.completed")) {
		t.Fatalf("strict fallback did not replace invalid output: %s", raw)
	}
	code, raw = completeRequest(t, chat, "/v1/responses", fmt.Sprintf(schema, false, 5))
	requireStatus(t, code, 200, raw)
	equal(t, "schema named json_object", at(object(t, []byte(wire.Load().(string))), "response_format", "type"), "json_schema")

	code, raw = completeRequest(t, chat, "/v1beta/models/route:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"candidateCount":3}}`)
	requireStatus(t, code, 400, raw)
}

func TestPortableCompactionSummary(t *testing.T) {
	var wire atomic.Value
	wire.Store("")
	client := mockClient(func(path, body string) (string, string) {
		wire.Store(body)
		if strings.Contains(path, "interactions") {
			return "text/event-stream", "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"i1\",\"model\":\"gemini-4-carbon\",\"status\":\"completed\"}}\n\n"
		}
		if strings.Contains(path, "responses") {
			return "text/event-stream", "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-6-astra\",\"status\":\"completed\",\"output\":[]}}\n\n"
		}
		return "text/event-stream", chatReply
	})
	g, _ := google.NewCompleter("gemini-4-carbon", google.WithClient(client), google.WithToken("test"))
	c, _ := openai.NewCompleter("https://mock.invalid", "gpt-4o", openai.WithClient(client), openai.WithToken("test"))
	r, _ := openai.NewResponder("https://mock.invalid", "gpt-6-astra", openai.WithClient(client), openai.WithToken("test"))
	for _, u := range []provider.Completer{g, c, r} {
		wire.Store("")
		code, raw := completeRequest(t, signatures.ScopedTo("new-upstream", u), "/v1/messages", `{"model":"route","max_tokens":20,"messages":[{"role":"assistant","content":[{"type":"compaction","content":"The code is ALPHA-7."}]},{"role":"user","content":"Recall the code."}]}`)
		body := wire.Load().(string)
		requireStatus(t, code, 200, raw)
		if !strings.Contains(body, "ALPHA-7") {
			t.Fatalf("%T lost summary: %s", u, body)
		}
	}
}

func TestGeminiGeneratedMedia(t *testing.T) {
	client := mockClient(func(path, body string) (string, string) {
		if !strings.Contains(body, `"response_format":{"type":"image"}`) {
			t.Errorf("lost requested modality: %s", body)
		}
		return "text/event-stream", `data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"gemini-4-carbon","status":"in_progress"}}

data: {"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"image","mime_type":"image/png"}]}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"BEFORE_IMAGE"}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"image","data":"aW1hZ2U="}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"AFTER_IMAGE"}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"document","mime_type":"application/pdf","uri":"https://example.org/asset.pdf"}}

data: {"event_type":"step.stop","index":0}

data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"completed","usage":{"total_input_tokens":7,"total_output_tokens":2}}}

`
	})
	g, _ := google.NewCompleter("gemini-4-carbon", google.WithToken("test"), google.WithClient(client))
	for _, op := range []string{"generateContent", "streamGenerateContent?alt=sse"} {
		status, raw := completeRequest(t, g, "/v1beta/models/route:"+op, `{"contents":[{"role":"user","parts":[{"text":"test"}]}],"generationConfig":{"responseModalities":["IMAGE"]}}`)
		requireStatus(t, status, 200, raw)
		before, image, after := bytes.Index(raw, []byte("BEFORE_IMAGE")), bytes.Index(raw, []byte("aW1hZ2U=")), bytes.Index(raw, []byte("AFTER_IMAGE"))
		if before < 0 || image < before || after < image || !bytes.Contains(raw, []byte("image/png")) || !bytes.Contains(raw, []byte(`"fileUri":"https://example.org/asset.pdf"`)) {
			t.Fatalf("lost or reordered media: %s", raw)
		}
	}
}

func TestFailedImageDownload(t *testing.T) {
	for _, code := range []int{404, 200} {
		client := &http.Client{Transport: upstreamTransport(func(r *http.Request) (*http.Response, error) {
			status, body := 200, `{"created":1213,"data":[{"url":"https://mock.invalid/output.png"}]}`
			if r.Method == http.MethodGet {
				status, body = code, "file expired"
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}
		x, _ := xai.NewRenderer("grok-imagine-image", xai.WithClient(client))
		o, _ := openai.NewRenderer("https://mock.invalid", "gpt-image-2.5-flare", openai.WithToken("test"), openai.WithClient(client))
		for _, renderer := range []provider.Renderer{x, o} {
			cfg := &config.Config{Policy: noop.New()}
			cfg.RegisterRenderer("im", renderer)
			status, _, raw := post(t, configuredGateway(t, cfg), "/v1/images/generations", map[string]any{"model": "im", "prompt": "test", "response_format": "url"})
			requireStatus(t, status, 502, raw)
		}
	}
}

func TestTranslatedStreamTerminalCorrection(t *testing.T) {
	client := mockClient(func(path, body string) (string, string) {
		return "text/event-stream", `data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra","status":"in_progress","output":[]}}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"DRAFT_VALUE","annotations":[]}]}}

data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-6-astra","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"FINAL_VALUE","annotations":[]}]}],"usage":{"input_tokens":32,"output_tokens":7,"total_tokens":39}}}

`
	})
	r, _ := openai.NewResponder("https://mock.invalid", "gpt-6-astra", openai.WithClient(client), openai.WithToken("test"))
	for _, stream := range []bool{false, true} {
		for _, p := range protocols(stream) {
			cfg := &config.Config{Policy: noop.New()}
			cfg.RegisterCompleter("contract-model", r)
			status, _, raw := post(t, configuredGateway(t, cfg), p.path, p.body)
			requireStatus(t, status, 200, raw)
			if stream && p.name != "responses" {
				if !bytes.Contains(raw, []byte("error")) {
					t.Fatalf("%s accepted stale stream: %s", p.name, raw)
				}
			} else if !bytes.Contains(raw, []byte("FINAL_VALUE")) {
				t.Fatalf("%s lost final value: %s", p.name, raw)
			}
		}
	}
}

func TestClaudeReplayDistinctCallIDs(t *testing.T) {
	var wire atomic.Value
	wire.Store("")
	client := mockClient(func(path, body string) (string, string) {
		wire.Store(body)
		return "text/event-stream", claudeReply
	})
	ant, _ := anthropic.NewCompleter("https://mock.invalid", "claude-sonnet-4-6", anthropic.WithToken("test"), anthropic.WithClient(client))
	code, raw := completeRequest(t, ant, "/v1/responses", `{"model":"route","input":[{"role":"user","content":"check"},{"type":"function_call","call_id":"task.1","name":"lookup","arguments":"{}"},{"type":"function_call","call_id":"task_1","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"task.1","output":"A"},{"type":"function_call_output","call_id":"task_1","output":"B"}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`)
	requireStatus(t, code, 200, raw)
	body := object(t, []byte(wire.Load().(string)))
	first := at(body, "messages", 1, "content", 0, "id")
	second := at(body, "messages", 1, "content", 1, "id")
	if first == nil || second == nil || first == second {
		t.Fatalf("ambiguous call IDs: %v", body)
	}
	equal(t, "first result", at(body, "messages", 2, "content", 0, "tool_use_id"), first)
	equal(t, "second result", at(body, "messages", 2, "content", 1, "tool_use_id"), second)
}
