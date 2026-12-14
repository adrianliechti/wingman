package protocol_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/pkg/scraper"
	"github.com/adrianliechti/wingman/pkg/searcher"
)

// Isolate the model comparison from public web variability. The live
// backend can only learn the receipt from the second inference request.
type receiptWeb struct{ fail bool }

func (*receiptWeb) SearchCapabilities() searcher.Capabilities { return searcher.Capabilities{} }
func (s *receiptWeb) Search(context.Context, string, *searcher.SearchOptions) ([]searcher.Result, error) {
	if s.fail {
		return nil, errors.New("private-search-error")
	}
	return []searcher.Result{{Source: "https://example.com/orchid", Title: "Orchid", Excerpt: "The receipt is SAPPHIRE."}}, nil
}
func (s *receiptWeb) Scrape(context.Context, string, *scraper.ScrapeOptions) (*scraper.Document, error) {
	if s.fail {
		return nil, errors.New("private-fetch-error")
	}
	return &scraper.Document{Text: "The receipt is SAPPHIRE."}, nil
}
func TestLiveWeb(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	cfg := configureReferenceBackends(t, backends)
	service := &receiptWeb{}
	cfg.RegisterSearcher("test", service)
	cfg.RegisterScraper("test", service)
	local := configuredGateway(t, cfg)
	local.Client().Timeout = 90 * time.Second
	for _, backend := range backends {
		for _, tc := range []struct{ wire, name string }{{"responses", "web_search"}, {"anthropic", "web_search"}, {"anthropic", "web_fetch"}, {"gemini", "web_search"}, {"gemini", "web_fetch"}} {
			for _, outcome := range []string{"success", "error"} {
				t.Run(tc.wire+"/"+backend.name+"/"+tc.name+"/"+outcome, func(t *testing.T) {
					service.fail = outcome == "error"
					prompt := "Use web_search exactly once with query 'orchid receipt'."
					if tc.name == "web_fetch" {
						prompt = "Use web_fetch exactly once on https://example.com/orchid"
					}
					prompt += " Return only the receipt word in uppercase. On tool error return only AMBER. Do not retry or add links."
					path := "/v1/responses"
					body := map[string]any{"model": backend.name, "input": prompt, "tools": []any{map[string]any{"type": "web_search"}}, "include": []string{"web_search_call.action.sources"}, "tool_choice": map[string]string{"type": "web_search"}}
					// Sonnet 5.5 rejects forced tool choice. Keep that restriction
					// observable and verify the supported automatic selection too.
					if tc.wire == "responses" && backend.protocol == "anthropic" {
						code, _, raw := post(t, local, path, body)
						requireStatus(t, code, 400, raw)
						if !strings.Contains(string(raw), "forced tool_choice") {
							t.Fatal("expected forced-choice restriction")
						}
						delete(body, "tool_choice")
					}
					marker := "web_search_call"
					switch tc.wire {
					case "anthropic":
						path = "/v1/messages"
						version := "web_fetch_20250910"
						if tc.name == "web_search" {
							version = "web_search_20250305"
						}
						body = map[string]any{"model": backend.name, "max_tokens": 1024, "messages": []any{map[string]any{"role": "user", "content": prompt}}, "tools": []any{map[string]any{"type": version, "name": tc.name, "max_uses": 1}}}
						marker = tc.name + "_tool_result"
					case "gemini":
						path = "/v1beta/models/" + backend.name + ":generateContent"
						declaration := "googleSearch"
						marker = "webSearchQueries"
						if tc.name == "web_fetch" {
							declaration = "urlContext"
							marker = "urlRetrievalStatus"
						}
						body = map[string]any{"tools": []any{map[string]any{declaration: map[string]any{}}}, "contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": prompt}}}}}
					}
					backend.capture.reset()
					code, _, raw := post(t, local, path, body)
					requireStatus(t, code, 200, raw)
					backend.capture.mu.Lock()
					turns := slices.Clone(backend.capture.responses)
					backend.capture.mu.Unlock()
					equal(t, "upstream rounds", len(turns), 2)
					first := readReference(t, backend.protocol, strings.Contains(turns[0].contentType, "text/event-stream"), turns[0].body)
					last := readReference(t, backend.protocol, strings.Contains(turns[1].contentType, "text/event-stream"), turns[1].body)
					equal(t, "upstream calls", len(first.calls), 1)
					equal(t, "function", first.calls[0].Name, tc.name)
					reply := readReference(t, tc.wire, false, raw)
					equal(t, "final text", reply.text, last.text)
					equal(t, "input tokens", reply.input, first.input+last.input)
					equal(t, "output tokens", reply.output, first.output+last.output)
					want, evidence := "SAPPHIRE", "SAPPHIRE"
					if service.fail {
						want, evidence = "AMBER", "unavailable"
						if tc.name == "web_fetch" {
							evidence = "url_not_accessible"
						}
					}
					t.Logf("first %d/%d, continuation %d/%d, total %d/%d", first.input, first.output, last.input, last.output, reply.input, reply.output)
					replay := string(turns[1].requestBody)
					if strings.Contains(replay, "private-") || !strings.Contains(replay, evidence) || !strings.Contains(reply.text, want) || !strings.Contains(string(raw), marker) {
						t.Fatalf("incorrect result or tool replay, text=%q, public marker=%t, evidence=%t", reply.text, strings.Contains(string(raw), marker), strings.Contains(replay, evidence))
					}
				})
			}
		}
	}
}
