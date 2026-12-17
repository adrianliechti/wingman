package toolsearch

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

type decideFunc func(context.Context, *provider.DecisionInput) (*provider.Decision, error)

func (f decideFunc) Decide(ctx context.Context, in *provider.DecisionInput) (*provider.Decision, error) {
	return f(ctx, in)
}

func TestRank(t *testing.T) {
	catalog := []provider.Tool{
		{Name: "eager", Description: "weather", Parameters: map[string]any{}},
		{Name: "weather_history", Description: "Weather for past dates", Deferred: new(true)},
		{Name: "weather", Description: "Current forecast", Deferred: new(true)},
		{Name: "getCity", Description: "City lookup", Deferred: new(true), Parameters: map[string]any{"properties": map[string]any{"postal_code": map[string]any{"description": "municipality identifier"}}}},
		{Name: "crm", Description: "customers", Tools: []provider.Tool{{Name: "lookup", Deferred: new(true)}, {Name: "update", Deferred: new(true)}}},
	}
	idx := buildIndex(catalog)
	for _, tc := range []struct {
		args  string
		regex bool
		want  []string
	}{
		{`{"query":"WEATHER"}`, false, []string{"weather", "weather_history"}},
		{`{"query":"weat","limit":1}`, false, []string{"weather_history"}},
		{`{"query":"city"}`, false, []string{"getCity"}},
		{`{"query":"postal municipality"}`, false, []string{"getCity"}},
		{`{"query":"customers"}`, false, []string{"crm_lookup", "crm_update"}},
		{`{"pattern":"(?i)^crm_UP"}`, true, []string{"crm_update"}},
		{`{"pattern":"^postal_code$"}`, true, []string{"getCity"}},
		{`{"query":"none"}`, false, nil},
		{`{"pattern":"^eager$"}`, true, nil},
	} {
		got, err := idx.search(t.Context(), tc.args, tc.regex, nil)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v", tc.args, got, err)
		}
	}
	for _, args := range []string{"{", `{}`, `{"pattern":"   "}`, `{"pattern":"("}`, `{"pattern":"a","limit":0}`, fmt.Sprintf(`{"pattern":%q}`, strings.Repeat("a", 201))} {
		if _, err := idx.search(t.Context(), args, true, nil); err == nil {
			t.Errorf("accepted %s", args)
		}
	}
}

func TestDecisionShortlistAndFallback(t *testing.T) {
	var tools []provider.Tool
	for i := range 500 {
		tools = append(tools, provider.Tool{Name: fmt.Sprintf("stock_%03d", i), Description: strings.Repeat("a", 300) + "PRIVATE_SUFFIX", Deferred: new(true), Parameters: map[string]any{"secret": "PRIVATE_SCHEMA"}})
	}
	idx := buildIndex(tools)
	calls := 0
	decision := func(label string, err error) provider.Decider {
		return decideFunc(func(ctx context.Context, input *provider.DecisionInput) (*provider.Decision, error) {
			calls++
			if err := input.Validate(); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(input)
			if len(input.Questions[0].Choice.Options) != 33 || strings.Contains(string(data), "PRIVATE_") || len(input.Messages) != 0 {
				t.Fatal("unbounded decision evidence")
			}
			return &provider.Decision{Answers: []provider.DecisionAnswer{{ID: "tool", Choice: &provider.ChoiceAnswer{Choice: label}}}}, err
		})
	}
	options := decision("4", nil)
	got, err := idx.search(t.Context(), `{"query":"stock","limit":2}`, false, options)
	if err != nil || !slices.Equal(got, []string{"stock_004", "stock_000"}) {
		t.Fatalf("promotion: %v, %v", got, err)
	}
	got, err = idx.search(t.Context(), `{"query":"equities"}`, false, options)
	if err != nil || !slices.Equal(got, []string{"stock_004"}) {
		t.Fatalf("synonym: %v, %v", got, err)
	}
	got, err = idx.search(t.Context(), `{"query":"stock_499","limit":1}`, false, options)
	if err != nil || !slices.Equal(got, []string{"stock_499"}) {
		t.Fatalf("exact: %v %v", got, err)
	}
	got, err = idx.search(t.Context(), `{"pattern":"^stock_","limit":2}`, true, options)
	if calls != 2 || err != nil || !slices.Equal(got, []string{"stock_000", "stock_001"}) {
		t.Fatalf("unexpected calls or regex: %d %v %v", calls, got, err)
	}
	for _, d := range []provider.Decider{nil, decision("none", nil), decision("5000", nil), decision("4", errors.New("timeout"))} {
		got, err := idx.search(t.Context(), `{"query":"stock"}`, false, d)
		if err != nil || len(got) != defaultLimit || got[0] != "stock_000" {
			t.Fatalf("wrong fallback: %v %v", got, err)
		}
	}
	options = decision("4", provider.ErrRejected)
	if _, err := idx.search(t.Context(), `{"query":"stock"}`, false, options); !errors.Is(err, provider.ErrRejected) {
		t.Fatalf("ignored policy: %v", err)
	}
}

func TestQualifiedToolNameSkipsDecision(t *testing.T) {
	idx := buildIndex([]provider.Tool{
		{Name: "files", Tools: []provider.Tool{
			{Name: "list", Description: "Edit files", Deferred: new(true)},
			{Name: "edit", Kind: provider.ToolKindCustom, Deferred: new(true)},
		}},
		{Name: "other", Tools: []provider.Tool{{Name: "edit", Deferred: new(true)}}},
	})
	decider := decideFunc(func(context.Context, *provider.DecisionInput) (*provider.Decision, error) {
		t.Fatal("exact tool name incurred a model request")
		return nil, nil
	})
	for _, name := range []string{"files_edit", "files.edit", "Files.Edit"} {
		got, err := idx.search(t.Context(), fmt.Sprintf(`{"query":%q,"limit":1}`, name), false, decider)
		if err != nil || !slices.Equal(got, []string{"files_edit"}) {
			t.Fatalf("%s: %v, %v", name, got, err)
		}
	}
}
