package api_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/server"
	"github.com/adrianliechti/wingman/server/openai/decisions"
	"github.com/adrianliechti/wingman/test/webtest"

	"github.com/stretchr/testify/require"
)

func TestDecisionGuardPreviewAndEnforcement(t *testing.T) {
	var fetches atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/decisions" {
			fetches.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "directory")
			return
		}
		var req decisions.Request
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			t.Error(err)
			return
		}
		if req.Model != "selected-model" || len(req.Questions) != 6 {
			t.Errorf("model = %q, questions = %d", req.Model, len(req.Questions))
		}
		response := decisions.Response{Model: req.Model}
		for _, q := range req.Questions {
			if q.Name == nil || q.Type != "predicate" {
				t.Error("expected a named predicate")
				return
			}
			answer := decisions.Answer{Name: q.Name, Type: "predicate", Probability: new(0.0)}
			if *q.Name == "people" {
				switch {
				case strings.Contains(string(req.Input), "/refusal"):
					answer.Type, answer.Probability = "refusal", nil
				case strings.Contains(string(req.Input), "/mira-sol/ivo-reed"):
					answer.Probability = new(0.75)
				default:
					answer.Probability = new(0.74)
				}
			}
			response.Answers = append(response.Answers, answer)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.MarshalWrite(w, response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)

	path := filepath.Join(t.TempDir(), "config.yaml")
	settings := fmt.Sprintf(`
providers:
  - type: openai
    url: %s/v1
    token: test
    models:
      gpt-6-luna:
      classifier: {id: selected-model, type: decider}
guards:
  dlp:
    type: decision
    model: classifier
    threshold: 0.75
    rules: {forecast: Discloses unreleased revenue}
scrapers:
  web: {type: fetch, guard: dlp}
`, upstream.URL)
	if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	fetch, err := cfg.Scraper("web")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path, guardID, preview string
		status                 int
		wantFetches            int32
	}{
		{"/mira-sol", "dlp", `{"flagged":false}`, 200, 1},
		{"/mira-sol/ivo-reed", "", `{"flagged":true,"categories":[{"name":"people","score":0.75}]}`, 200, 0},
		{"/refusal", "dlp", "", 400, 0},
	} {
		input := upstream.URL + tc.path
		before := fetches.Load()
		body := fmt.Sprintf(`{"model":%q,"text":%q}`, tc.guardID, input)
		w := webtest.Send(t, s, "/v1/guard", body, nil)
		if w.Code != tc.status || fetches.Load() != before {
			t.Fatalf("preview of %s: HTTP %d, %s, fetches=%d", tc.path, w.Code, w.Body, fetches.Load()-before)
		}
		if tc.preview != "" {
			require.JSONEq(t, tc.preview, w.Body.String())
		}
		_, err := fetch.Scrape(t.Context(), input, nil)
		if (err == nil) != (tc.wantFetches == 1) || fetches.Load()-before != tc.wantFetches {
			t.Fatalf("scrape of %s: error=%v, fetches=%d", tc.path, err, fetches.Load()-before)
		}
	}
}
