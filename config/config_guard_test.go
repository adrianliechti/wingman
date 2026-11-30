package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adrianliechti/wingman/pkg/guard"
	"github.com/adrianliechti/wingman/pkg/guard/custom"
	"github.com/adrianliechti/wingman/pkg/researcher"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
)

type fakeGuardServer struct {
	custom.UnimplementedGuardServer
}

func (s *fakeGuardServer) Check(ctx context.Context, req *custom.CheckRequest) (*custom.CheckResponse, error) {
	if !strings.Contains(strings.ToLower(req.GetText()), "blocked") {
		return &custom.CheckResponse{}, nil
	}

	return &custom.CheckResponse{
		Flagged: true,

		Categories: []*custom.Category{
			{Name: "test", Score: 1},
		},
	}, nil
}

func startFakeGuard(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	server := grpc.NewServer()
	custom.RegisterGuardServer(server, &fakeGuardServer{})

	go server.Serve(listener)
	t.Cleanup(server.Stop)

	return "grpc://" + listener.Addr().String()
}

func TestCustomGuardBlocksAndAllowsRequests(t *testing.T) {
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("page content"))
	}))
	t.Cleanup(origin.Close)

	cfg, err := parseTestConfig(t, `
guards:
  fake:
    type: custom
    url: `+startFakeGuard(t)+`
scrapers:
  web: {type: fetch, guard: fake}
`)
	if err != nil {
		t.Fatal(err)
	}

	p, err := cfg.Scraper("web")

	if err != nil {
		t.Fatal(err)
	}

	if _, err := p.Scrape(context.Background(), origin.URL+"/blocked", nil); !isFlagged(err) {
		t.Fatalf("scrape error = %v", err)
	}

	if requests.Load() != 0 {
		t.Fatal("flagged scrape reached the origin")
	}

	document, err := p.Scrape(context.Background(), origin.URL+"/article", nil)

	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(document.Text, "page content") {
		t.Fatalf("document = %q", document.Text)
	}

	if requests.Load() != 1 {
		t.Fatalf("origin requests = %d, want 1", requests.Load())
	}
}

func isFlagged(err error) bool {
	var flagged *guard.FlaggedError

	if !errors.As(err, &flagged) {
		return false
	}

	return len(flagged.Categories) == 1 && flagged.Categories[0].Name == "test"
}

func TestDecisionGuardConfiguration(t *testing.T) {
	const prefix = "\nguards:\n  dlp:\n    "
	for _, fields := range []string{
		"type: decision",
		"type: decision\n    model: gpt-6-luna\n    max_people: 0\n    threshold: 1\n    rules: {forecast: Discloses unreleased revenue}",
	} {
		cfg, err := parseTestConfig(t, testDecisionProviders+prefix+fields)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.Guard("dlp"); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ providers, fields, want string }{
		{"", "type: decision", "no decision model configured"},
		{testDecisionProviders, "type: decision\n    model: gpt-6-sol", "decision model not found"},
		{testDecisionProviders, "type: decision\n    max_people: -1", "max_people"},
		{testDecisionProviders, "type: decision\n    threshold: .nan", "threshold"},
		{testDecisionProviders, "type: decision\n    rules: {people: foo}", "already exists"},
		{testDecisionProviders, "type: decision\n    rules: {forecast: ' '}", "nonempty condition"},
		{testDecisionProviders, "type: decision\n    url: https://unused.example", "model's provider"},
		{"", "type: openai\n    max_people: 1", "require guard type decision"},
	} {
		if _, err := parseTestConfig(t, tc.providers+prefix+tc.fields); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("config %q: got %v, want %q", tc.fields, err, tc.want)
		}
	}
}

func TestWebProviderGuardConfiguration(t *testing.T) {
	guardURL := startFakeGuard(t)
	sentinel := errors.New("upstream called")
	for _, family := range []string{"searchers", "scrapers", "researchers"} {
		for _, guarded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/guarded=%v", family, guarded), func(t *testing.T) {
				recorder := tracetest.NewSpanRecorder()
				provider := trace.NewTracerProvider(trace.WithSpanProcessor(recorder))
				previous := otel.GetTracerProvider()
				otel.SetTracerProvider(provider)
				t.Cleanup(func() {
					otel.SetTracerProvider(previous)
					_ = provider.Shutdown(context.Background())
				})
				previousClient := http.DefaultClient
				t.Cleanup(func() { http.DefaultClient = previousClient })
				calls := 0
				http.DefaultClient = &http.Client{Transport: googleTranslatorRoundTripFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return nil, sentinel
				})}
				guardField := ""
				if guarded {
					guardField = ", guard: fake"
				}
				cfg, err := parseTestConfig(t, fmt.Sprintf("guards:\n  fake: {type: custom, url: %s}\n%s:\n  web: {type: exa, token: test%s}\n", guardURL, family, guardField))
				if err != nil {
					t.Fatal(err)
				}
				switch family {
				case "searchers":
					p, e := cfg.Searcher("web")
					if e != nil {
						t.Fatal(e)
					}
					_, err = p.Search(t.Context(), "blocked", nil)
				case "scrapers":
					p, e := cfg.Scraper("web")
					if e != nil {
						t.Fatal(e)
					}
					_, err = p.Scrape(t.Context(), "https://example.com/blocked", nil)
				case "researchers":
					p, e := cfg.Researcher("web")
					if e != nil {
						t.Fatal(e)
					}
					_, err = researcher.Collect(p.Research(t.Context(), "blocked", nil))
				}
				wantSpans, wantCalls := 1, 1
				if guarded {
					wantSpans, wantCalls = 2, 0
					if _, ok := errors.AsType[*guard.FlaggedError](err); !ok {
						t.Fatalf("error = %v", err)
					}
				} else if !errors.Is(err, sentinel) {
					t.Fatalf("error = %v", err)
				}
				spans := recorder.Ended()
				if len(spans) != wantSpans || calls != wantCalls {
					t.Fatalf("spans=%d calls=%d", len(spans), calls)
				}
				parent := spans[len(spans)-1]
				if parent.Status().Code != codes.Error {
					t.Fatal("provider error was not recorded")
				}
				if guarded {
					child := spans[0]
					if child.Name() != "guard fake" || child.Parent().SpanID() != parent.SpanContext().SpanID() || child.SpanContext().TraceID() != parent.SpanContext().TraceID() {
						t.Fatal("guard span is not a child of provider span")
					}
				}
			})
		}
	}
}
