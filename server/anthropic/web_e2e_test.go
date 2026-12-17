package anthropic

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/scraper"
	"github.com/adrianliechti/wingman/pkg/searcher"
	"github.com/adrianliechti/wingman/server/gemini"
	"github.com/adrianliechti/wingman/server/openai/responses"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

type webService struct {
	t                 *testing.T
	fail              bool
	searches, fetches int
}

const sourceURL = "https://example.com/orchid"

func (*webService) SearchCapabilities() searcher.Capabilities { return searcher.Capabilities{} }
func (s *webService) Search(_ context.Context, query string, o *searcher.SearchOptions) ([]searcher.Result, error) {
	s.searches++
	require.Equal(s.t, "orchid", query)
	require.Equal(s.t, []string{"blocked.test"}, o.Exclude)
	if s.fail {
		return nil, errors.New("private credentials")
	}
	return []searcher.Result{{Source: "https://www.blocked.test/", Title: "excluded"}, {Source: sourceURL, Title: "Orchid", Excerpt: "receipt-one"}}, nil
}
func (s *webService) Scrape(_ context.Context, url string, o *scraper.ScrapeOptions) (*scraper.Document, error) {
	s.fetches++
	require.Equal(s.t, sourceURL, url)
	require.True(s.t, o.PublicOnly)
	return &scraper.Document{Text: "receipt-two"}, nil
}

func webFinal(backend string) string {
	return map[string]string{"claude": claudeFeatureStream, "gemini": geminiFeatureStream, "openai": responsesFeatureStream}[backend]
}

// Exercise the real adapters, including streamed and final-only upstream
// calls. A private call must become a public server result exactly once.
func TestHostedWebAcrossProviders(t *testing.T) {
	for _, backend := range []string{"claude", "gemini", "openai"} {
		for _, api := range []string{"responses", "messages", "gemini"} {
			for _, stream := range []bool{false, true} {
				for _, fail := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/stream=%t/error=%t", api, backend, stream, fail), func(t *testing.T) {
						cfg := &config.Config{Policy: noop.New()}
						service := &webService{t: t, fail: fail}
						cfg.RegisterSearcher("web", service)
						cfg.RegisterScraper("web", service)
						wires := []string{functionStream(backend, "web_search", "lookup", `{"query":"orchid"}`)}
						fetch := api != "responses" && !fail
						if fetch {
							wires = append(wires, functionStream(backend, "web_fetch", "page", `{"url":"`+sourceURL+`"}`))
						}
						answer := "sorry"
						if !fail {
							answer = "🌷 [reference](" + sourceURL + ")"
						}
						wires = append(wires, strings.ReplaceAll(webFinal(backend), `"done"`, `"`+answer+`"`))
						var requests []string
						client := searchClient(t, func(body map[string]any) {
							data, err := json.Marshal(body)
							require.NoError(t, err)
							requests = append(requests, string(data))
						}, wires...)
						cfg.RegisterCompleter("target", clientFunctionBackend(t, backend, client))
						r := chi.NewRouter()
						New(cfg).Attach(r)
						gemini.New(cfg).Attach(r)
						responses.New(cfg).Attach(r)
						path := "/" + api
						body := map[string]any{"model": "target", "stream": stream}
						blocked := []string{"blocked.test"}
						switch api {
						case "messages":
							body["max_tokens"] = 1024
							body["messages"] = []any{map[string]any{"role": "user", "content": "orchid"}}
							body["tools"] = []any{map[string]any{"type": "web_search_20250305", "name": "web_search", "blocked_domains": blocked}, map[string]any{"type": "web_fetch_20250910", "name": "web_fetch"}}
						case "responses":
							body["input"] = "orchid"
							body["tools"] = []any{map[string]any{"type": "web_search", "filters": map[string]any{"blocked_domains": blocked}}}
							body["include"] = []string{"web_search_call.action.sources"}
						case "gemini":
							path = "/models/target:generateContent"
							if stream {
								path = "/models/target:streamGenerateContent?alt=sse"
							}
							body = map[string]any{"contents": map[string]any{"role": "user", "parts": map[string]string{"text": "orchid"}}, "tools": []any{map[string]any{"google_search": map[string]any{"exclude_domains": blocked}}, map[string]any{"url_context": map[string]any{}}}}
						}
						rec := featurePost(t, r, path, body)
						raw := rec.Body.String()
						require.Equal(t, 200, rec.Code, raw)
						require.Len(t, requests, len(wires), raw)
						require.Equal(t, 1, service.searches)
						require.Contains(t, requests[0], "web_search")
						require.NotContains(t, requests[0], "web_search_20")
						require.Contains(t, requests[1], "lookup")
						require.NotContains(t, requests[1], "excluded")
						require.NotContains(t, requests[1], "private credentials")
						require.NotContains(t, raw, "receipt-one")
						require.NotContains(t, raw, `"type":"function_call"`)
						require.NotContains(t, raw, `"type":"tool_use"`)
						require.NotContains(t, raw, `"functionCall"`)
						require.Contains(t, raw, answer)
						if fail {
							require.Contains(t, requests[1], "unavailable")
						} else {
							require.Contains(t, requests[1], "receipt-one")
							require.Contains(t, raw, sourceURL)
						}
						if fetch {
							require.Equal(t, 1, service.fetches)
							require.Contains(t, requests[2], "receipt-two")
							require.Contains(t, requests[2], "page")
						}
						switch api {
						case "gemini":
							require.Contains(t, raw, "webSearchQueries")
							if fetch {
								require.Contains(t, raw, "groundingChunks")
								require.Contains(t, raw, "URL_RETRIEVAL_STATUS_SUCCESS")
							}
						case "messages":
							require.Contains(t, raw, `"web_search_requests":1`)
							if fail {
								require.Contains(t, raw, "web_search_tool_result_error")
							} else {
								require.Contains(t, raw, "receipt-two")
								require.Contains(t, raw, `"web_fetch_requests":1`)
							}
							blocks := progressOutput(t, rec, api, stream)
							require.Equal(t, "server_tool_use", blocks[0].(map[string]any)["type"])
							require.Equal(t, "web_search_tool_result", blocks[1].(map[string]any)["type"])
							require.Equal(t, blocks[0].(map[string]any)["id"], blocks[1].(map[string]any)["tool_use_id"])
						case "responses":
							if stream {
								require.Contains(t, raw, "response.web_search_call.searching")
							}
							if !fail {
								require.Contains(t, raw, "url_citation")
								require.Contains(t, raw, `"start_index":14`)
							}
							blocks := progressOutput(t, rec, api, stream)
							first := blocks[0].(map[string]any)
							require.Equal(t, "web_search_call", first["type"])
							require.Equal(t, map[bool]string{true: "failed", false: "completed"}[fail], first["status"])
							require.Equal(t, "orchid", first["action"].(map[string]any)["query"])
						}
					})
				}
			}
		}
	}
}

func TestHostedWebProviderSwitch(t *testing.T) {
	for _, disable := range []bool{false, true} {
		t.Run(fmt.Sprintf("disable_prior_urls=%t", disable), func(t *testing.T) {
			service := &webService{t: t}
			cfg := &config.Config{Policy: noop.New()}
			cfg.RegisterSearcher("s", service)
			cfg.RegisterScraper("f", service)
			cfg.RegisterCompleter("source", clientFunctionBackend(t, "openai", searchClient(t, func(map[string]any) {},
				functionStream("openai", "web_search", "search_1", `{"query":"orchid"}`), responsesFeatureStream)))
			var sent []string
			cfg.RegisterCompleter("destination", clientFunctionBackend(t, "gemini", searchClient(t, func(m map[string]any) {
				data, _ := json.Marshal(m)
				sent = append(sent, string(data))
			}, functionStream("gemini", "web_fetch", "fetch_1", `{"url":"`+sourceURL+`"}`), geminiFeatureStream)))
			r := chi.NewRouter()
			New(cfg).Attach(r)
			user := map[string]string{"role": "user", "content": "search orchid"}
			search := map[string]any{"type": "web_search_20250305", "name": "web_search", "blocked_domains": []string{"blocked.test"}}
			req := map[string]any{"model": "source", "tools": []any{search}, "messages": []any{user}, "max_tokens": 500}
			blocks := progressOutput(t, featurePost(t, r, "/messages", req), "messages", false)
			fetch := map[string]any{"type": "web_fetch_20260318", "name": "web_fetch"}
			if disable {
				fetch["url_sources"] = map[string]any{"server_tool_results": map[string]any{"type": "none"}}
			}
			req["model"] = "destination"
			req["tools"] = []any{fetch}
			req["messages"] = []any{user, map[string]any{"role": "assistant", "content": blocks}, map[string]any{"role": "user", "content": "read the first result"}}
			rec := featurePost(t, r, "/messages", req)
			require.Equal(t, 200, rec.Code, rec.Body.String())
			require.Len(t, sent, 2)
			require.Contains(t, sent[0], sourceURL)
			require.NotContains(t, sent[0], "receipt-one")
			require.Equal(t, 1, service.searches)
			if disable {
				require.Zero(t, service.fetches)
				require.Contains(t, rec.Body.String(), "url_not_in_prior_context")
			} else {
				require.Equal(t, 1, service.fetches)
				require.Contains(t, sent[1], "receipt-two")
			}
		})
	}
}
