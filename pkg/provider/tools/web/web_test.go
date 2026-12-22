package web

import (
	"context"
	"iter"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/researcher"
	"github.com/adrianliechti/wingman/pkg/scraper"
	"github.com/adrianliechti/wingman/pkg/tokens"
	"github.com/stretchr/testify/require"
)

type research struct{ calls int }

func (s *research) Research(_ context.Context, q string, _ *researcher.ResearchOptions) iter.Seq2[*researcher.Result, error] {
	s.calls++
	return func(yield func(*researcher.Result, error) bool) {
		yield(&researcher.Result{Progress: "starting"}, nil)
		yield(&researcher.Result{Content: q + " [source](https://example.org/notes) and http://localhost/other"}, nil)
	}
}

type page struct{ calls int }

func (s *page) Scrape(_ context.Context, _ string, opts *scraper.ScrapeOptions) (*scraper.Document, error) {
	if !opts.PublicOnly {
		panic("unguarded scrape")
	}
	s.calls++
	return &scraper.Document{Text: strings.Repeat("This is untrusted 🌷 content. ", 50)}, nil
}

func TestWebConfiguration(t *testing.T) {
	var opts provider.CompleteOptions
	for _, name := range []string{Search, Fetch} {
		require.Error(t, Services{}.Attach(&opts, nil, name, Options{}))
	}
	require.Empty(t, opts.Tools)
	r := &research{}
	s := Services{Researcher: r}
	require.Error(t, s.Attach(&opts, nil, Search, Options{Blocked: []string{"example.org"}}))
	require.Error(t, s.Attach(&opts, nil, Fetch, Options{}))
	require.NoError(t, s.Attach(&opts, nil, Search, Options{Limit: new(1)}))
	require.Error(t, s.Attach(&opts, nil, Search, Options{}))
	require.Zero(t, r.calls)
	run := opts.HostedTools[Search]
	call := provider.ToolCall{Name: Search, Arguments: `{"query":"orchid"}`}
	result, err := run(t.Context(), call, nil)
	require.NoError(t, err)
	result.Kind, result.Name = provider.ToolKindHosted, Search
	data := Read(&result)
	require.Contains(t, data.Report, "orchid")
	require.Len(t, data.Sources, 1)
	require.Equal(t, "https://example.org/notes", data.Sources[0].URL)
	require.Equal(t, string(result.Payload), result.Parts[0].Text)
	limited, err := run(t.Context(), call, []provider.Content{provider.ToolResultContent(result)})
	require.NoError(t, err)
	require.Equal(t, provider.ToolResultFailed, limited.Status)
	require.Contains(t, string(limited.Payload), "max_uses_exceeded")
	for _, args := range []string{`{"query":""}`, `{"query":"ok","url":"https://example.org"}`, `{"query":"` + strings.Repeat("a", 1001) + `"}`} {
		bad, err := run(t.Context(), provider.ToolCall{Arguments: args}, nil)
		require.NoError(t, err)
		require.Equal(t, provider.ToolResultFailed, bad.Status)
	}
	require.Equal(t, 1, r.calls)
}

func TestWebFetchRestrictions(t *testing.T) {
	raw := "https://docs.example.org/notes"
	for _, tc := range []struct {
		name, url string
		o         Options
		want      string
	}{
		{"supplied", raw, Options{Allowed: []string{"Example.org"}}, ""},
		{"invented", raw + "/new", Options{}, "url_not_in_prior_context"},
		{"local", "http://127.0.0.1", Options{}, "url_not_allowed"},
		{"filter", raw, Options{Blocked: []string{"example.org"}}, "url_not_allowed"},
		{"unicode", "https://docs。example.org/notes", Options{Blocked: []string{"example.org"}}, "url_not_allowed"},
		{"lookalike", "https://notexample.org", Options{Allowed: []string{"example.org"}}, "url_not_allowed"},
		{"userDisabled", raw, Options{NoUserURLs: true}, "url_not_in_prior_context"},
		{"structured", raw, Options{NoUserURLs: true, PriorURLs: []string{raw}}, ""},
		{"serverDisabled", raw, Options{NoUserURLs: true, NoServerURLs: true, PriorURLs: []string{raw}}, "url_not_in_prior_context"},
		{"length", raw, Options{MaxURLLength: 10}, "url_too_long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts provider.CompleteOptions
			p := &page{}
			tc.o.MaxTokens = new(10)
			messages := []provider.Message{provider.UserMessage("Please check [notes](" + raw + ")"), provider.AssistantMessage(tc.url)}
			require.NoError(t, Services{Scraper: p}.Attach(&opts, messages, Fetch, tc.o))
			result, err := opts.HostedTools[Fetch](t.Context(), provider.ToolCall{Arguments: `{"url":"` + tc.url + `"}`}, nil)
			require.NoError(t, err)
			result.Kind = provider.ToolKindHosted
			data := Read(&result)
			require.Equal(t, tc.want, data.Error)
			if tc.want != "" {
				require.Zero(t, p.calls)
				return
			}
			require.Equal(t, 1, p.calls)
			require.Len(t, data.Sources, 1)
			value := data.Sources[0].Text
			require.NotEmpty(t, value)
			require.True(t, utf8.ValidString(value))
			require.LessOrEqual(t, tokens.Text("claude-sonnet-5", value), 10)
		})
	}
}

func TestWebFetchURLEndingInParenthesis(t *testing.T) {
	for _, raw := range []string{
		"https://en.wikipedia.org/wiki/Rust_(programming_language)",
		"https://en.wikipedia.org/wiki/The_Office_(U.S.)",
	} {
		for _, prompt := range []string{"Summarize " + raw, "Summarize this (" + raw + ").", "Summarize [this](" + raw + ")."} {
			var opts provider.CompleteOptions
			require.NoError(t, Services{Scraper: &page{}}.Attach(&opts, []provider.Message{provider.UserMessage(prompt)}, Fetch, Options{}))
			result, err := opts.HostedTools[Fetch](t.Context(), provider.ToolCall{Arguments: `{"url":"` + raw + `"}`}, nil)
			require.NoError(t, err)
			result.Kind = provider.ToolKindHosted
			require.Empty(t, Read(&result).Error, prompt)
		}
	}
}
