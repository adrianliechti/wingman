package protocol_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/adapter/signatures"
	"github.com/adrianliechti/wingman/pkg/provider/anthropic"
	"github.com/adrianliechti/wingman/pkg/provider/bedrock"
	"github.com/adrianliechti/wingman/pkg/provider/google"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/pkg/provider/xai"
	"github.com/adrianliechti/wingman/pkg/router"
	"github.com/adrianliechti/wingman/pkg/router/roundrobin"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
)

// The regular OpenAI backend uses Responses. Include Chat Completions as a
// separate wire protocol since many compatible servers only speak Chat.
type matrixTarget struct {
	name, wire, model, key string
}

var matrixTargets = []matrixTarget{
	{"openai-responses", "responses", liveOpenAIModel, "OPENAI_API_KEY"},
	{"anthropic", "anthropic", liveAnthropicModel, "ANTHROPIC_API_KEY"},
	{"gemini", "interactions", liveGeminiModel, "GEMINI_API_KEY"},
	{"bedrock", "converse", "eu.anthropic.claude-sonnet-5-5", "AWS_BEARER_TOKEN_BEDROCK"},
	{"xai", "responses", "grok-4.7", "XAI_API_KEY"},
	{"openai-chat", "chat", "gpt-4o", "OPENAI_API_KEY"},
}

func target(name string) matrixTarget {
	for _, b := range matrixTargets {
		if b.name == name {
			return b
		}
	}
	panic("unknown matrix target: " + name)
}

func newBackend(name, model, key string, client *http.Client) (provider.Completer, error) {
	switch name {
	case "openai-responses":
		return openai.NewResponder("https://api.openai.com/v1", model, openai.WithClient(client), openai.WithToken(key), openai.WithMaxRetries(0))
	case "openai-chat":
		return openai.NewCompleter("https://api.openai.com/v1", model, openai.WithClient(client), openai.WithToken(key), openai.WithMaxRetries(0))
	case "anthropic":
		return anthropic.NewCompleter("https://api.anthropic.com", model, anthropic.WithClient(client), anthropic.WithToken(key), anthropic.WithMaxRetries(0))
	case "gemini":
		return google.NewCompleter(model, google.WithClient(client), google.WithToken(key))
	case "bedrock":
		return bedrock.NewCompleter(model, bedrock.WithClient(client))
	case "xai":
		return xai.NewCompleter(model, xai.WithClient(client), xai.WithToken(key))
	default:
		return nil, fmt.Errorf("unknown backend %q", name)
	}
}

// Only the remote transport is scripted. The HTTP gateway, router, provider
// adapters, SDK request serializers and stream decoders all run normally.
type exchange struct {
	provider.Completer
	request atomic.Pointer[[]byte]
}

func (x *exchange) body(t *testing.T) map[string]any {
	t.Helper()
	raw := x.request.Load()
	if raw == nil {
		t.Fatal("expected an upstream request")
	}
	return object(t, *raw)
}

func scripted(t *testing.T, b matrixTarget, scenario string) *exchange {
	t.Helper()
	if b.wire == "converse" {
		// Never consult local profiles, credential processes or instance metadata.
		t.Setenv("AWS_REGION", "eu-west-1")
		t.Setenv("AWS_ACCESS_KEY_ID", "synthetic")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
		t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
		t.Setenv("AWS_CONFIG_FILE", "/dev/null")
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
		t.Setenv("AWS_PROFILE", "")
		t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	}
	code, mime, body := 200, "text/event-stream", ""
	switch scenario {
	case "timeout":
	case "rate-limit":
		code, mime, body = 429, "application/json", `{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"slow down"}}`
	case "unavailable":
		code, mime, body = 503, "application/json", `{"error":{"code":503,"status":"UNAVAILABLE","message":"try again"}}`
	default:
		mime, body = nativeStream(t, b.wire, scenario)
	}
	x := new(exchange)
	client := &http.Client{Transport: upstreamTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if !x.request.CompareAndSwap(nil, &raw) {
			t.Errorf("unexpected second request to %s", b.name)
			return nil, fmt.Errorf("unexpected retry")
		}
		if scenario == "timeout" {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	c, err := newBackend(b.name, b.model, "test", client)
	if err != nil {
		t.Fatal(err)
	}
	x.Completer = signatures.ScopedTo(b.name, c)
	return x
}

func matrixGateway(t *testing.T, members []provider.Completer, opts ...router.Option) *httptest.Server {
	t.Helper()
	c, err := roundrobin.NewCompleter(members, opts...)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Policy: noop.New()}
	cfg.RegisterCompleter("contract-model", c)
	return configuredGateway(t, cfg)
}

const matrixJSON = `{"code":"LIME"}`

// Fixed native fixtures are independent of the gateway's response encoders.
func nativeStream(t *testing.T, wire, scenario string) (string, string) {
	t.Helper()
	text := answer
	if scenario == "second" {
		text = "SECOND_TURN"
	}
	if scenario == "schema" {
		text = matrixJSON
	}
	if wire == "converse" {
		return "application/vnd.amazon.eventstream", converseFixture(t, scenario, text)
	}
	var events []string
	switch wire {
	case "chat":
		delta := fmt.Sprintf(`{"role":"assistant","content":%q}`, text)
		stop := "stop"
		if scenario == "tool" {
			stop = "tool_calls"
			delta = `{"role":"assistant","tool_calls":[{"index":0,"id":"call_zurich","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Zürich\"}"}}]}`
		}
		events = []string{
			fmt.Sprintf(`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":%s}]}`, delta),
			fmt.Sprintf(`{"id":"chat_1","choices":[{"index":0,"delta":{},"finish_reason":%q}],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`, stop),
			"[DONE]",
		}
	case "responses":
		item := fmt.Sprintf(`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":%q,"annotations":[]}]}`, text)
		if scenario == "tool" {
			item = `{"type":"function_call","id":"fc_1","call_id":"call_zurich","name":"weather","arguments":"{\"city\":\"Zürich\"}","status":"completed"}`
		}
		events = []string{
			`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}`,
			fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, item),
			fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[%s],"usage":{"input_tokens":5,"output_tokens":7,"total_tokens":12}}}`, item),
		}
		if scenario != "tool" {
			delta := fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":%q}`, text)
			events = []string{events[0], delta, events[1], events[2]}
		}
		if scenario == "interrupted" {
			events = events[:2]
		}
	case "anthropic":
		start, delta, stop := `{"type":"text","text":""}`, fmt.Sprintf(`{"type":"text_delta","text":%q}`, text), "end_turn"
		if scenario == "tool" {
			start = `{"type":"tool_use","id":"call_zurich","name":"weather","input":{}}`
			delta = `{"type":"input_json_delta","partial_json":"{\"city\":\"Zürich\"}"}`
			stop = "tool_use"
		}
		events = []string{`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}`}
		i := 0
		if scenario == "thinking" {
			events = append(events, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"A short plan"}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"CLAUDE_PRIVATE_STATE"}}`,
				`{"type":"content_block_stop","index":0}`)
			i++
		}
		events = append(events, fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, start),
			fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, i, delta),
			fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i),
			fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":7}}`, stop), `{"type":"message_stop"}`)
	case "interactions":
		start, delta, stop := `{"type":"model_output","content":[]}`, fmt.Sprintf(`{"type":"text","text":%q}`, text), "completed"
		if scenario == "tool" {
			start = `{"type":"function_call","id":"call_zurich","name":"weather","arguments":{}}`
			delta = `{"type":"arguments_delta","arguments":"{\"city\":\"Zürich\"}"}`
			stop = "requires_action"
		}
		events = []string{
			`{"event_type":"interaction.created","interaction":{"id":"i1","status":"in_progress"}}`,
			fmt.Sprintf(`{"event_type":"step.start","index":0,"step":%s}`, start),
			fmt.Sprintf(`{"event_type":"step.delta","index":0,"delta":%s}`, delta),
			`{"event_type":"step.stop","index":0}`,
			fmt.Sprintf(`{"event_type":"interaction.completed","interaction":{"id":"i1","status":%q,"usage":{"total_input_tokens":5,"total_output_tokens":7}}}`, stop),
		}
	default:
		t.Fatalf("unknown protocol %q", wire)
	}
	var out strings.Builder
	for _, e := range events {
		if wire == "anthropic" {
			fmt.Fprintf(&out, "event: %s\n", object(t, []byte(e))["type"])
		}
		fmt.Fprintf(&out, "data: %s\n\n", e)
	}
	return "text/event-stream", out.String()
}

func converseFixture(t *testing.T, scenario, text string) string {
	t.Helper()
	var body bytes.Buffer
	encoder := eventstream.NewEncoder()
	write := func(kind, payload string) {
		t.Helper()
		if err := encoder.Encode(&body, eventstream.Message{
			Headers: eventstream.Headers{
				{Name: ":message-type", Value: eventstream.StringValue("event")},
				{Name: ":event-type", Value: eventstream.StringValue(kind)},
				{Name: ":content-type", Value: eventstream.StringValue("application/json")},
			}, Payload: []byte(payload),
		}); err != nil {
			t.Fatal(err)
		}
	}
	write("messageStart", `{"role":"assistant"}`)
	stop := "end_turn"
	if scenario == "schema" {
		stop = "tool_use"
		write("contentBlockStart", `{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"schema_1","name":"response"}}}`)
		write("contentBlockDelta", fmt.Sprintf(`{"contentBlockIndex":0,"delta":{"toolUse":{"input":%q}}}`, text))
	} else if scenario == "tool" {
		stop = "tool_use"
		write("contentBlockStart", `{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"call_zurich","name":"weather"}}}`)
		write("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"toolUse":{"input":"{\"city\":\"Zürich\"}"}}}`)
	} else {
		write("contentBlockDelta", fmt.Sprintf(`{"contentBlockIndex":0,"delta":{"text":%q}}`, text))
	}
	write("contentBlockStop", `{"contentBlockIndex":0}`)
	write("messageStop", fmt.Sprintf(`{"stopReason":%q}`, stop))
	write("metadata", `{"usage":{"inputTokens":5,"outputTokens":7,"totalTokens":12},"metrics":{"latencyMs":12}}`)
	return body.String()
}
