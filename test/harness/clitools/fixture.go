// Package clitools runs the installed CLIs through the HTTP handlers and provider
// SDKs. Only the model's HTTP transport is scripted.
package clitools

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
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
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	messages "github.com/adrianliechti/wingman/server/anthropic"
	"github.com/adrianliechti/wingman/server/openai/responses"
	"github.com/adrianliechti/wingman/test/harness"

	"github.com/go-chi/chi/v5"
)

const (
	Responses = "gpt-6.3-astra"
	Messages  = "claude-sonnet-5-5"
	Answer    = "WINGMAN_E2E_OK"
)

// Calls in the same turn are delivered together. Evidence must appear in the
// matching result before the model may issue another call or answer.
type Call struct {
	ID, Name, Namespace string
	Args                map[string]string
	Evidence            string
	Failed              bool
}

// Script returns one batch of calls per request, followed by a final answer.
type Script struct {
	Model    string
	Turns    [][]Call
	Answer   string
	requests atomic.Int32
}

func (s *Script) Start(t *testing.T, clientModel string) harness.Endpoint {
	t.Helper()
	if s.Answer == "" {
		s.Answer = Answer
	}
	client := &http.Client{Transport: s}
	var c provider.Completer
	var err error
	switch {
	case strings.HasPrefix(s.Model, "gpt-"):
		c, err = openai.NewResponder("", s.Model, openai.WithToken("fixture"), openai.WithClient(client))
	case s.Model == Messages:
		c, err = anthropic.NewCompleter("", s.Model, anthropic.WithToken("fixture"), anthropic.WithClient(client))
	default:
		t.Fatal("unknown backend", s.Model)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if n := int(s.requests.Load()); n != len(s.Turns)+1 {
			t.Errorf("got %d model requests, want %d", n, len(s.Turns)+1)
		}
	})
	return Gateway(t, clientModel, signatures.ScopedTo(s.Model, c))
}

// Gateway serves both CLI protocols against a single configured completer.
func Gateway(t *testing.T, model string, c provider.Completer) harness.Endpoint {
	t.Helper()
	cfg := &config.Config{Policy: noop.New()}
	cfg.RegisterCompleter(model, c)
	router := chi.NewRouter()
	router.Route("/v1", func(r chi.Router) {
		responses.New(cfg).Attach(r)
		messages.New(cfg).Attach(r)
	})
	local := httptest.NewServer(router)
	t.Cleanup(local.Close)
	return harness.Endpoint{Name: "wingman", BaseURL: local.URL + "/v1", APIKey: "fixture"}
}

type declaration struct {
	Name  string        `json:"name"`
	Type  string        `json:"type"`
	Tools []declaration `json:"tools"`
}

type block struct {
	Type      string         `json:"type"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Namespace string         `json:"namespace"`
	CallID    string         `json:"call_id"`
	ToolUseID string         `json:"tool_use_id"`
	Arguments string         `json:"arguments"`
	Input     jsontext.Value `json:"input"`
	Output    jsontext.Value `json:"output"`
	Content   jsontext.Value `json:"content"`
	Tools     []declaration  `json:"tools"`
	IsError   bool           `json:"is_error"`
}

func (s *Script) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	i := int(s.requests.Add(1)) - 1
	if i > len(s.Turns) {
		return nil, fmt.Errorf("unexpected model request %d", i+1)
	}
	var body struct {
		Tools    []declaration `json:"tools"`
		Input    []block       `json:"input"`
		Messages []block       `json:"messages"`
	}
	path := "/v1/responses"
	if s.Model == Messages {
		path = "/v1/messages"
	}
	if r.Method != http.MethodPost || r.URL.Path != path {
		return nil, fmt.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
	}
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		return nil, err
	}
	declared := map[string]bool{}
	var history []block
	separator := "."
	if s.Model != Messages {
		history = body.Input
		for _, p := range body.Input {
			if p.Type == "additional_tools" {
				body.Tools = append(body.Tools, p.Tools...)
			}
		}
	} else {
		separator = "_"
		for _, m := range body.Messages {
			if m.Content.Kind() != '[' {
				continue
			}
			var parts []block
			if err := json.Unmarshal(m.Content, &parts); err != nil {
				return nil, err
			}
			history = append(history, parts...)
		}
	}
	for _, tool := range body.Tools {
		if tool.Type == "namespace" {
			for _, m := range tool.Tools {
				if m.Type == "function" {
					declared[tool.Name+"."+m.Name] = true
				}
			}
		} else if tool.Type == "function" || s.Model == Messages {
			declared[tool.Name] = true
		}
	}
	if i > 0 {
		for _, c := range s.Turns[i-1] {
			if err := s.checkReplay(c, history); err != nil {
				return nil, err
			}
		}
	}
	var calls []Call
	if i < len(s.Turns) {
		calls = s.Turns[i]
	}
	for _, c := range calls {
		name := c.qualifiedName(separator)
		if !declared[name] {
			return nil, fmt.Errorf("model request %d is missing tool %s", i+1, name)
		}
	}
	var stream string
	if s.Model != Messages {
		u := harness.NewResponsesStream(s.Model)
		for _, c := range calls {
			// OpenAI can omit the default functions namespace.
			u.Call("fc_"+c.ID, c.ID, c.Name, c.fragments()...)
		}
		if len(calls) == 0 {
			u.Message("msg_final", "final_answer", s.Answer)
		}
		stream = u.Finish("completed", nil)
	} else {
		stream = s.messageStream(calls)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)), Request: r}, nil
}

// Split inside the input object to exercise argument reconstruction.
func (c Call) fragments() []string {
	args, _ := json.Marshal(c.Args)
	return []string{string(args[:2]), string(args[2:])}
}

func (c Call) qualifiedName(separator string) string {
	if c.Namespace != "" {
		return c.Namespace + separator + c.Name
	}
	return c.Name
}

func (s *Script) checkReplay(c Call, history []block) error {
	var called, answered int
	for _, p := range history {
		var input, output jsontext.Value
		switch {
		case s.Model != Messages && p.Type == "function_call" && p.CallID == c.ID && p.Name == c.Name && p.Namespace == c.Namespace:
			input = jsontext.Value(p.Arguments)
		case s.Model == Messages && p.Type == "tool_use" && p.ID == c.ID && p.Name == c.qualifiedName("_"):
			input = p.Input
		case s.Model != Messages && p.Type == "function_call_output" && p.CallID == c.ID:
			if strings.Contains(string(p.Output), "Tool execution failed.") != c.Failed {
				return fmt.Errorf("unexpected failure status for %s: %.200s", c.ID, p.Output)
			}
			output = p.Output
		case s.Model == Messages && p.Type == "tool_result" && p.ToolUseID == c.ID:
			if p.IsError != c.Failed {
				return fmt.Errorf("unexpected is_error for %s: %.200s", c.ID, p.Content)
			}
			output = p.Content
		}
		if input != nil {
			var args map[string]any
			if err := json.Unmarshal(input, &args); err != nil {
				return err
			}
			for k, v := range c.Args {
				if args[k] != v {
					return fmt.Errorf("call %s lost argument %s", c.ID, k)
				}
			}
			called++
		}
		if output != nil {
			if called != 1 || !strings.Contains(string(output), c.Evidence) {
				return fmt.Errorf("call %s missing result evidence: %.200s", c.ID, output)
			}
			answered++
		}
	}
	if called != 1 || answered != 1 {
		return fmt.Errorf("expected one replay for %s, got %d calls and %d results", c.ID, called, answered)
	}
	return nil
}

func (s *Script) messageStream(calls []Call) string {
	var b strings.Builder
	event := func(kind string, data map[string]any) {
		data["type"] = kind
		raw, _ := json.Marshal(data)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", kind, raw)
	}
	event("message_start", map[string]any{"message": map[string]any{"type": "message", "id": "msg_fixture", "model": Messages, "role": "assistant", "content": []any{}, "usage": map[string]int{"input_tokens": 12, "output_tokens": 0}}})
	reason := "tool_use"
	for i, c := range calls {
		event("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "tool_use", "id": c.ID, "name": c.qualifiedName("_"), "input": map[string]any{}}})
		for _, part := range c.fragments() {
			event("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": part}})
		}
		event("content_block_stop", map[string]any{"index": i})
	}
	if len(calls) == 0 {
		reason = "end_turn"
		event("content_block_start", map[string]any{"index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
		event("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "text_delta", "text": s.Answer}})
		event("content_block_stop", map[string]any{"index": 0})
	}
	event("message_delta", map[string]any{"delta": map[string]string{"stop_reason": reason}, "usage": map[string]int{"output_tokens": 7}})
	event("message_stop", map[string]any{})
	return b.String()
}
