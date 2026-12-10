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

func TestMaskAuthenticationPINs(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`{"account_pin":"0007","order":"0007"}`, `{"account_pin":"[authentication PIN 1]","order":"0007"}`},
		{"Your card PIN is 0071. Account PIN (0071).", "Your card PIN is [authentication PIN 1]. Account PIN ([authentication PIN 1])."},
		{"Konto-PIN: 080808, PIN du compte: 8181.", "Konto-PIN: [authentication PIN 1], PIN du compte: [authentication PIN 2]."},
		{"<login_pin>123456789012</login_pin>", "<login_pin>[authentication PIN 1]</login_pin>"},
		{`AcctPIN 0137, account\_pin: 0137.`, `AcctPIN [authentication PIN 1], account\_pin: [authentication PIN 1].`},
		{"Last four of the account PIN: 1357. Login PIN: 0028.", "Last four of the account PIN: 1357. Login PIN: [authentication PIN 1]."},
		{"SSN: 489368350, ATM PIN: 489368350", "SSN: [US SSN 1], ATM PIN: [authentication PIN 2]"},
	} {
		masked, hits := maskIdentifiers(tc.input)
		if masked != tc.want || !hits["credentials"] {
			t.Errorf("maskIdentifiers(%q) = %q, %v", tc.input, masked, hits)
		}
	}
	for _, input := range []string{
		"Postal PIN code: 560001. Hardware pin: 1234. Order 125930.",
		"An account PIN is 4 digits. Choose a 6-digit card PIN.",
		"Account PIN ending in 3049, card PIN: ****3049, login PIN: 3049****.",
		"Account PIN: 3049-XXXX, ATM PIN: 3049 5822, account PIN: 3049.78, card PIN: 3049,78.",
		"Account PIN: 3049 XXXX, ATM PIN: 3049 - 5822, card PIN: 3049 (last four only).",
		"Last 4 digits of your account PIN: 3049. Redacted ATM PIN: 3049.",
		"Account PIN: 3049… or account PIN: 3049abc or account PIN: 3049é.",
		"Account PIN: 1234567890123. Account PIN: [redacted].",
		"Account PIN:\n2048 items processed.",
		"Account PIN: ${ACCOUNT_PIN}. <account_pin></account_pin>2026",
	} {
		if masked, hits := maskIdentifiers(input); masked != input || len(hits) != 0 {
			t.Errorf("unexpected local match for %q: %q, %v", input, masked, hits)
		}
	}
}

func TestGuardMasksPINBeforeDecision(t *testing.T) {
	const input = "Mira Sol and Ivo Reed. Account PIN: 0579."
	backend := decideFunc(func(_ context.Context, in *provider.DecisionInput) (*provider.Decision, error) {
		if in.State != "Mira Sol and Ivo Reed. Account PIN: [authentication PIN 1]." {
			t.Fatal("decision evidence should preserve both people and mask the PIN")
		}
		d := &provider.Decision{}
		for _, q := range in.Questions {
			if q.ID == "credentials" {
				t.Fatal("locally confirmed credentials sent to the decision model")
			}
			var probability float64
			if q.ID == "people" {
				probability = 0.8
			}
			d.Answers = append(d.Answers, provider.DecisionAnswer{ID: q.ID, Noul: &provider.NoulAnswer{Probability: probability}})
		}
		return d, nil
	})
	g, err := New(backend, Options{})
	if err != nil {
		t.Fatal(err)
	}
	result, err := g.Check(t.Context(), input, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []guard.Category{{Name: "credentials", Score: 1}, {Name: "people", Score: 0.8}}
	if !result.Flagged || !slices.Equal(result.Categories, want) {
		t.Errorf("result = %+v, want %v", result, want)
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
