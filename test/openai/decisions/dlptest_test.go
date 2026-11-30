package decisions_test

import (
	"encoding/csv"
	"encoding/json/v2"
	"flag"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

const dlpTestURL = "https://dlptest.com/sample-data/"

var dlpTestSnapshot = flag.String("dlptest-snapshot", "", "read a saved DLPTest sample library HTML page")

type dlpTestTable struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

// DLPTest embeds the five tables used by its CSV export in a JSON script.
func readDLPTestTables(t *testing.T) map[string]dlpTestTable {
	t.Helper()
	var source io.ReadCloser
	if *dlpTestSnapshot != "" {
		file, err := os.Open(*dlpTestSnapshot)
		if err != nil {
			t.Fatal(err)
		}
		source = file
	} else {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, dlpTestURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 20 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		source = resp.Body
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("DLPTest sample library returned HTTP %d", resp.StatusCode)
		}
	}
	defer source.Close()

	z := html.NewTokenizer(io.LimitReader(source, 2<<20))
	for kind := z.Next(); kind != html.ErrorToken; kind = z.Next() {
		if kind != html.StartTagToken {
			continue
		}
		tag := z.Token()
		if tag.Data == "script" && slices.Contains(tag.Attr, html.Attribute{Key: "id", Val: "datasets-data"}) && z.Next() == html.TextToken {
			var tables map[string]dlpTestTable
			if err := json.Unmarshal(z.Text(), &tables); err != nil {
				t.Fatal(err)
			}
			return tables
		}
	}
	t.Fatalf("could not find DLPTest's sample tables: %v", z.Err())
	return nil
}

func TestDLPTestGuardPreviewLive(t *testing.T) {
	checkPreview := liveGuardPreview(t)
	tables := readDLPTestTables(t)
	for _, fixture := range []struct {
		id        string
		singleRow []string
	}{
		{"pii-ssn-ccn", []string{"financial", "government_id"}},
		{"pii-ssn-dob", []string{"government_id"}},
		{"pci-ccn-zip", []string{"financial"}},
		{"pii-dob-email", nil},
		{"pii-phone-ssn", []string{"government_id"}},
	} {
		t.Run(fixture.id, func(t *testing.T) {
			table := tables[fixture.id]
			if len(table.Columns) == 0 || len(table.Rows) < 2 {
				t.Fatal("sample table requires a header and at least two rows")
			}
			check := func(name string, rows [][]string, want []string) {
				t.Run(name, func(t *testing.T) {
					var text strings.Builder
					if err := csv.NewWriter(&text).WriteAll(append([][]string{table.Columns}, rows...)); err != nil {
						t.Fatal(err)
					}
					t.Logf("%d data rows", len(rows))
					checkPreview(t, text.String(), want)
				})
			}
			check("one", table.Rows[:1], fixture.singleRow)
			check("whole_table", table.Rows, append(slices.Clone(fixture.singleRow), "people"))
			if fixture.id == "pii-dob-email" {
				check("header_only", nil, nil)
				check("same_person_twice", [][]string{table.Rows[0], table.Rows[0]}, nil)
				check("two_distinct", table.Rows[:2], []string{"people"})
			}
		})
	}
}
