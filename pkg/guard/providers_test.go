package guard_test

import (
	"context"
	"errors"
	"iter"
	"testing"

	"github.com/adrianliechti/wingman/pkg/auth"
	"github.com/adrianliechti/wingman/pkg/guard"
	"github.com/adrianliechti/wingman/pkg/researcher"
	"github.com/adrianliechti/wingman/pkg/scraper"
	"github.com/adrianliechti/wingman/pkg/searcher"
)

type stubGuard struct {
	err      error
	flagged  bool
	empty    bool
	requests []string
}

func (g *stubGuard) Check(ctx context.Context, text string, options *guard.CheckOptions) (*guard.Result, error) {
	g.requests = append(g.requests, text)

	if g.err != nil {
		return nil, g.err
	}
	if g.empty {
		return nil, nil
	}

	if !g.flagged {
		return &guard.Result{}, nil
	}

	return &guard.Result{
		Flagged: true,

		Categories: []guard.Category{
			{Name: "test", Score: 0.5},
		},
	}, nil
}

type stubScraper struct {
	called bool
}

func (p *stubScraper) Scrape(ctx context.Context, url string, options *scraper.ScrapeOptions) (*scraper.Document, error) {
	p.called = true
	return &scraper.Document{Text: "content"}, nil
}

type stubSearcher struct {
	called bool
}

func (p *stubSearcher) Search(ctx context.Context, query string, options *searcher.SearchOptions) ([]searcher.Result, error) {
	p.called = true
	return []searcher.Result{{Source: "https://example.com"}}, nil
}

func (p *stubSearcher) SearchCapabilities() searcher.Capabilities {
	return searcher.Capabilities{DateFilters: true}
}

type stubResearcher struct {
	called bool
}

func (p *stubResearcher) Research(ctx context.Context, instructions string, options *researcher.ResearchOptions) iter.Seq2[*researcher.Result, error] {
	return func(yield func(*researcher.Result, error) bool) {
		p.called = true
		yield(&researcher.Result{Content: "report"}, nil)
	}
}

func TestGuardChecksBeforeForwarding(t *testing.T) {
	g := &stubGuard{flagged: true}

	scrapeProvider := &stubScraper{}
	searchProvider := &stubSearcher{}
	researchProvider := &stubResearcher{}

	if _, err := scraper.WithGuard(g, scrapeProvider).Scrape(context.Background(), "https://example.com/blocked", nil); !isFlagged(err) {
		t.Fatalf("scrape error = %v", err)
	}

	if _, err := searcher.WithGuard(g, searchProvider).Search(context.Background(), "blocked query", nil); !isFlagged(err) {
		t.Fatalf("search error = %v", err)
	}

	_, err := researcher.Collect(researcher.WithGuard(g, researchProvider).Research(context.Background(), "blocked instructions", nil))

	if !isFlagged(err) {
		t.Fatalf("research error = %v", err)
	}

	if scrapeProvider.called || searchProvider.called || researchProvider.called {
		t.Fatal("provider called despite flagged content")
	}

	want := []string{"https://example.com/blocked", "blocked query", "blocked instructions"}

	if len(g.requests) != len(want) {
		t.Fatalf("guard requests = %v, want %v", g.requests, want)
	}

	for i, text := range want {
		if g.requests[i] != text {
			t.Fatalf("guard request[%d] = %q, want %q", i, g.requests[i], text)
		}
	}
}

func TestGuardForwardsAllowedRequests(t *testing.T) {
	g := &stubGuard{}

	scrapeProvider := &stubScraper{}
	searchProvider := &stubSearcher{}
	researchProvider := &stubResearcher{}

	if _, err := scraper.WithGuard(g, scrapeProvider).Scrape(context.Background(), "https://example.com", nil); err != nil {
		t.Fatal(err)
	}

	guardedSearcher := searcher.WithGuard(g, searchProvider)

	if _, err := guardedSearcher.Search(context.Background(), "query", nil); err != nil {
		t.Fatal(err)
	}

	if !guardedSearcher.SearchCapabilities().DateFilters {
		t.Fatal("capabilities not forwarded")
	}

	result, err := researcher.Collect(researcher.WithGuard(g, researchProvider).Research(context.Background(), "instructions", nil))

	if err != nil {
		t.Fatal(err)
	}

	if result.Content != "report" {
		t.Fatalf("content = %q", result.Content)
	}

	if !scrapeProvider.called || !searchProvider.called || !researchProvider.called {
		t.Fatal("provider not called")
	}
}

func TestGuardSkippedForExemptContext(t *testing.T) {
	g := &stubGuard{flagged: true}
	ctx := auth.WithUnguarded(context.Background())

	scrapeProvider := &stubScraper{}
	searchProvider := &stubSearcher{}
	researchProvider := &stubResearcher{}

	if _, err := scraper.WithGuard(g, scrapeProvider).Scrape(ctx, "https://example.com/blocked", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := searcher.WithGuard(g, searchProvider).Search(ctx, "blocked query", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := researcher.Collect(researcher.WithGuard(g, researchProvider).Research(ctx, "blocked instructions", nil)); err != nil {
		t.Fatal(err)
	}

	if !scrapeProvider.called || !searchProvider.called || !researchProvider.called {
		t.Fatal("provider not called")
	}

	if len(g.requests) != 0 {
		t.Fatalf("guard requests = %v, want none", g.requests)
	}
}

func TestGuardPropagatesGuardErrors(t *testing.T) {
	sentinel := errors.New("guard unavailable")
	for _, tc := range []struct {
		name  string
		guard *stubGuard
	}{
		{"unavailable", &stubGuard{err: sentinel}},
		{"empty response", &stubGuard{empty: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scrapeProvider := &stubScraper{}
			searchProvider := &stubSearcher{}
			researchProvider := &stubResearcher{}
			_, scrapeErr := scraper.WithGuard(tc.guard, scrapeProvider).Scrape(context.Background(), "https://example.com", nil)
			_, searchErr := searcher.WithGuard(tc.guard, searchProvider).Search(context.Background(), "query", nil)
			_, researchErr := researcher.Collect(researcher.WithGuard(tc.guard, researchProvider).Research(context.Background(), "instructions", nil))
			for _, err := range []error{scrapeErr, searchErr, researchErr} {
				if err == nil || (tc.guard.err != nil && !errors.Is(err, sentinel)) {
					t.Fatalf("error = %v", err)
				}
			}
			if scrapeProvider.called || searchProvider.called || researchProvider.called {
				t.Fatal("provider called without a guard decision")
			}
		})
	}
}

func TestGuardWithoutGuardReturnsProvider(t *testing.T) {
	scrapeProvider := &stubScraper{}
	searchProvider := &stubSearcher{}
	researchProvider := &stubResearcher{}

	if scraper.WithGuard(nil, scrapeProvider) != scraper.Provider(scrapeProvider) {
		t.Fatal("scraper wrapped without guard")
	}

	if searcher.WithGuard(nil, searchProvider) != searcher.Provider(searchProvider) {
		t.Fatal("searcher wrapped without guard")
	}

	if researcher.WithGuard(nil, researchProvider) != researcher.Provider(researchProvider) {
		t.Fatal("researcher wrapped without guard")
	}
}

type researcherFunc func(context.Context, string, *researcher.ResearchOptions) iter.Seq2[*researcher.Result, error]

func (f researcherFunc) Research(ctx context.Context, instructions string, options *researcher.ResearchOptions) iter.Seq2[*researcher.Result, error] {
	return f(ctx, instructions, options)
}

func TestResearcherPreservesStream(t *testing.T) {
	for _, stopEarly := range []bool{false, true} {
		name := "complete"
		if stopEarly {
			name = "stop early"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			options := &researcher.ResearchOptions{}
			progress := &researcher.Result{Progress: "working"}
			report := &researcher.Result{Content: "report"}
			sentinel := errors.New("upstream error")
			g := &stubGuard{}
			called, closed := false, false
			upstream := researcherFunc(func(gotCtx context.Context, input string, gotOptions *researcher.ResearchOptions) iter.Seq2[*researcher.Result, error] {
				called = true
				if gotCtx != ctx || input != "instructions" || gotOptions != options {
					t.Fatal("research arguments changed")
				}
				if len(g.requests) != 1 {
					t.Fatal("research started before the guard check")
				}
				return func(yield func(*researcher.Result, error) bool) {
					defer func() { closed = true }()
					if !yield(progress, nil) || !yield(report, nil) {
						return
					}
					yield(nil, sentinel)
				}
			})
			stream := researcher.WithGuard(g, upstream).Research(ctx, "instructions", options)
			if called || len(g.requests) != 0 {
				t.Fatal("research was not lazy")
			}
			count := 0
			for result, err := range stream {
				want := []*researcher.Result{progress, report, nil}[count]
				if result != want || (count < 2 && err != nil) || (count == 2 && !errors.Is(err, sentinel)) {
					t.Fatalf("item %d = (%v, %v)", count, result, err)
				}
				count++
				if stopEarly {
					break
				}
			}
			wantCount := 3
			if stopEarly {
				wantCount = 1
			}
			if count != wantCount || !closed {
				t.Fatalf("items = %d, closed = %v", count, closed)
			}
		})
	}
}

func isFlagged(err error) bool {
	var flagged *guard.FlaggedError
	return errors.As(err, &flagged) && len(flagged.Categories) == 1 && flagged.Categories[0].Name == "test"
}
