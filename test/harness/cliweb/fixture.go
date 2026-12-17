// Package cliweb exercises the installed CLIs and Wingman's actual HTTP
// handlers with a deterministic model and search service. No credentials
// or public web access are needed.
package cliweb

import (
	"context"
	"errors"
	"iter"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools"
	"github.com/adrianliechti/wingman/pkg/searcher"
	"github.com/adrianliechti/wingman/server/anthropic"
	"github.com/adrianliechti/wingman/server/openai/responses"
	"github.com/adrianliechti/wingman/test/harness"

	"github.com/go-chi/chi/v5"
)

type fixture struct {
	fail     bool
	searches atomic.Int32
}

func New(t *testing.T, model string, fail bool) harness.Endpoint {
	t.Helper()
	f := &fixture{fail: fail}
	cfg := &config.Config{Policy: noop.New()}
	cfg.RegisterCompleter(model, f)
	cfg.RegisterSearcher("fixture", f)
	router := chi.NewRouter()
	router.Route("/v1", func(r chi.Router) {
		anthropic.New(cfg).Attach(r)
		responses.New(cfg).Attach(r)
	})
	local := httptest.NewServer(router)
	t.Cleanup(func() {
		local.Close()
		if n := f.searches.Load(); n != 1 {
			t.Errorf("executed %d searches, want one", n)
		}
	})
	return harness.Endpoint{Name: "wingman", BaseURL: local.URL + "/v1", APIKey: "test"}
}

func (*fixture) SearchCapabilities() searcher.Capabilities { return searcher.Capabilities{} }

func (f *fixture) Search(_ context.Context, query string, _ *searcher.SearchOptions) ([]searcher.Result, error) {
	f.searches.Add(1)
	if f.fail || query != "orchid" {
		return nil, errors.New("fixture search failed")
	}
	return []searcher.Result{{Title: "Orchid", Source: "https://example.org/orchid", Excerpt: "SAPPHIRE"}}, nil
}

func (f *fixture) Complete(ctx context.Context, in []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return tools.Adapter{}.Complete(ctx, in, opts, f.generate)
}

// Claude Code first requests a client WebSearch call, then sends a
// separate Messages request containing the hosted search declaration.
// Codex starts at that second step on Responses.
func (f *fixture) generate(_ context.Context, in []provider.Message, opts *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		name, id := "web_search", "hosted"
		if slices.ContainsFunc(opts.Tools, func(t provider.Tool) bool { return t.Name == "WebSearch" }) {
			name, id = "WebSearch", "client"
		}
		if !slices.ContainsFunc(opts.Tools, func(t provider.Tool) bool { return t.Name == name }) {
			yield(nil, errors.New("CLI did not declare web search"))
			return
		}
		c := provider.ToolCallContent(provider.ToolCall{ID: id, Name: name, Arguments: `{"query":"orchid"}`})
		stop := provider.StopReasonToolUse
		// A client may append system instructions after a tool result.
		for _, message := range in {
			result, ok := message.ToolResult()
			if !ok || result.ID != id {
				continue
			}
			evidence, answer := "SAPPHIRE", "SAPPHIRE"
			if f.fail {
				evidence, answer = "unavailable", "AMBER"
				if id == "client" {
					evidence = "AMBER"
				}
			}
			if !slices.ContainsFunc(result.Parts, func(p provider.Part) bool { return strings.Contains(p.Text, evidence) }) {
				yield(nil, errors.New("CLI or gateway lost the search result"))
				return
			}
			c = provider.TextContent(answer)
			stop = provider.StopReasonEndTurn
			break
		}
		yield(&provider.Completion{
			ID: "response_" + id, Status: provider.CompletionStatusCompleted, StopReason: stop,
			Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{c}},
			Usage:   &provider.Usage{InputTokens: 12, OutputTokens: 6},
		}, nil)
	}
}
