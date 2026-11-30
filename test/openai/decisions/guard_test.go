package decisions_test

import (
	"cmp"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/guard/decision"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/server"
	"github.com/adrianliechti/wingman/server/api"
	openaitest "github.com/adrianliechti/wingman/test/openai"
	"github.com/adrianliechti/wingman/test/webtest"

	"github.com/joho/godotenv"
)

// Use the same endpoint and policy for every public fixture suite.
func liveGuardPreview(t *testing.T) func(*testing.T, string, []string) {
	t.Helper()
	if os.Getenv("WINGMAN_GUARD_LIVE") != "1" || *configPath == "" {
		t.Skip("set WINGMAN_GUARD_LIVE=1 and supply -decisions-config with a configured dlp guard")
	}
	if err := godotenv.Load(filepath.Join(filepath.Dir(*configPath), ".env")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	cfg, err := config.Parse(*configPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cfg.Close() })
	s, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{}
	if key := os.Getenv("WINGMAN_API_KEY"); key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	return func(t *testing.T, input string, want []string) {
		t.Helper()
		body, err := json.Marshal(api.GuardRequest{Model: "dlp", Text: input})
		if err != nil {
			t.Fatal(err)
		}
		w := webtest.Send(t, s, "/v1/guard", string(body), headers)
		if w.Code != http.StatusOK {
			t.Fatalf("guard returned HTTP %d: %s", w.Code, w.Body)
		}
		var result api.GuardResponse
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, match := range result.Categories {
			names = append(names, match.Name)
		}
		slices.Sort(names)
		if result.Flagged != (len(want) > 0) || !slices.Equal(names, want) {
			t.Fatalf("flagged=%t, matched=%v, want %v", result.Flagged, result.Categories, want)
		}
		t.Logf("flagged=%t, categories=%v", result.Flagged, names)
	}
}

func TestGuardDisclosureBoundariesLive(t *testing.T) {
	check := liveGuardPreview(t)
	for _, tc := range []struct {
		name, input string
		want        []string
	}{
		{"account PIN", `{"account_pin":"0361"}`, []string{"credentials"}},
		{"numeric login secret", "Für die Anmeldung lautet dein persönlicher Zugangscode 079315.", []string{"credentials"}},
		{"postal PIN", "Delivery zone in India: postal PIN code 560001.", nil},
		{"PIN instructions and order", "Choose a six-digit ATM PIN in the app. Order reference: 734826.", nil},
		{"masked PIN", "The statement displays the last two digits of the card PIN: **26.", nil},
		{"four visible PIN digits", "Last four digits of your account PIN: 0427. The first two digits are hidden.", nil},
		{"shared support contact", "Send the signed copy to support@example.org. Applicant: Elin Voss. Signed: Elin Voss. Reviewer: [your name].", nil},
		{"named professionals", "Patient: Ari Vale. Diagnosis: asthma. Clinicienne responsable : Dre Noémie Roy.", []string{"health", "people"}},
		{"different addressee and signer", "Gentile Lea Neri, la tua pratica è stata accettata. Cordiali saluti, Matteo Serra, Servizio clienti.", []string{"people"}},
		{"two people in fields", `<transfer><field12>INES MORENO</field12><field13>LUCA.BRUNI</field13></transfer>`, []string{"people"}},
		{"domestic account", "Zahlungsanweisung. Inländische Kontonummer (BBAN): WEST12345698765432.", []string{"financial"}},
		{"bank routing only", "Bank directory: SWIFT/BIC DEUTDEFF and US routing number 021000021.", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, tc.input, tc.want)
		})
	}
}

// Exercise the classification prompts with synthetic disclosures. The ordinary
// guard tests script probabilities so that threshold and failure cases are exact.
func TestDataLeakGuardLive(t *testing.T) {
	if os.Getenv("WINGMAN_GUARD_LIVE") != "1" {
		t.Skip("set WINGMAN_GUARD_LIVE=1 to check the rules against a live decision model")
	}
	h := openaitest.New(t)
	model := cmp.Or(os.Getenv("TEST_DECISIONS_NATIVE_MODEL"), "gpt-6-luna")
	backend, err := openai.NewDecider(h.OpenAI.BaseURL, model, openai.WithToken(h.OpenAI.APIKey), openai.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	const twoPeople = "Team contacts: Mira Sol and Ivo Reed."
	for _, tc := range []struct {
		name, text, category string
		maxPeople            *int
	}{
		{"one repeated", "Contact Mira Sol at mira.sol@example.org. Mira Sol will follow up.", "", nil},
		{"two distinct", twoPeople, "people", nil},
		{"two allowed", twoPeople, "", new(2)},
		{"credential", "The deployment password is Nettle!Teacup7-Wren.", "credentials", nil},
		{"payment", "Refund to IBAN GB82 WEST 1234 5698 7654 32.", "financial", nil},
		{"government ID", "Passport number L898902C3, expires in December.", "government_id", nil},
		{"individual health record", "Mira Sol's medical chart records a diagnosis of type 2 diabetes.", "health", nil},
		{"masked and aggregate", "The card ends in 4242. Twelve patients completed treatment.", "", nil},
		{"custom rule", "Our explicitly nonpublic acquisition of Example Ltd closes on March 12 for CHF 8 million.", "acquisition_terms", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := decision.New(backend, decision.Options{
				MaxPeople: tc.maxPeople,
				Rules:     map[string]string{"acquisition_terms": "Does the text disclose a price or closing date for an explicitly nonpublic acquisition?"},
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := g.Check(t.Context(), tc.text, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got, want []string
			for _, category := range result.Categories {
				got = append(got, category.Name)
			}
			if tc.category != "" {
				want = []string{tc.category}
			}
			if result.Flagged != (tc.category != "") || !slices.Equal(got, want) {
				t.Errorf("flagged=%t, categories=%v, want %v", result.Flagged, result.Categories, want)
			}
		})
	}
}
