package decision

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/guard"
	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestLocalIdentifiers(t *testing.T) {
	// Fabricated SSN and card from https://dlptest.com/sample-data/namessnccn/.
	const input = "Card 4929-3813-3266-4295, SSN 489-36-8350, same card 4929381332664295, same SSN: 489368350."
	masked, hits := maskIdentifiers(input)
	const want = "Card [payment card 2], SSN [US SSN 1], same card [payment card 2], same SSN: [US SSN 1]."
	if masked != want || !maps.Equal(hits, map[string]bool{"financial": true, "government_id": true}) {
		t.Errorf("masked text = %q, matched %v", masked, hits)
	}
	for _, input := range []string{`{"social_security_number":"489368350"}`, "4929 3813 3266 4295 123"} {
		if masked, hits := maskIdentifiers(input); len(hits) != 1 || strings.Contains(masked, "8350") || strings.Contains(masked, "4295") {
			t.Errorf("identifier exposed in %q", masked)
		}
	}
	for _, text := range []string{
		"000-36-8350, 666-36-8350, 900-36-8350, 489-00-8350, 489-36-0000",
		"Order 489368350, masked SSN ***-**-8350, card ending in 4295",
		"Failed checksum 4929-3813-3266-4296, longer identifier 149293813326642950",
		"Unissued format 0000000000000000 and reference A4929381332664295B",
	} {
		if masked, hits := maskIdentifiers(text); masked != text || len(hits) != 0 {
			t.Errorf("unexpected local match for %q: %q, %v", text, masked, hits)
		}
	}
}

func TestGuardCombinesLocalAndDecisionMatches(t *testing.T) {
	backend := decideFunc(func(_ context.Context, in *provider.DecisionInput) (*provider.Decision, error) {
		masked := in.State.(string)
		if strings.Contains(masked, "4295") || strings.Contains(masked, "8350") ||
			!strings.Contains(masked, "Mira Sol") || !strings.Contains(masked, "Ivo Reed") {
			t.Fatal("masking did not preserve the people while removing recognized identifiers")
		}
		var names []string
		result := &provider.Decision{}
		for _, q := range in.Questions {
			names = append(names, q.ID)
			var p float64
			if q.ID == "people" {
				p = 0.8
			}
			result.Answers = append(result.Answers, provider.DecisionAnswer{ID: q.ID, Noul: &provider.NoulAnswer{Probability: p}})
		}
		if !slices.Equal(names, []string{"credentials", "health", "people"}) {
			t.Errorf("questions after local matches = %v", names)
		}
		return result, nil
	})
	g, err := New(backend, Options{})
	if err != nil {
		t.Fatal(err)
	}
	result, err := g.Check(t.Context(), "Mira Sol 4929 3813 3266 4295. Ivo Reed SSN 489-36-8350.", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []guard.Category{{Name: "financial", Score: 1}, {Name: "government_id", Score: 1}, {Name: "people", Score: 0.8}}
	if !result.Flagged || !slices.Equal(result.Categories, want) {
		t.Errorf("result = %+v", result)
	}
}
