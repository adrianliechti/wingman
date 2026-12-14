package hardtest

import (
	"encoding/json/v2"
	"strings"
	"testing"
)

// The client tool scenarios run complete agent loops against simulated
// tools and check the resulting workspace, so a translation defect shows up
// as a wrong file or answer rather than only as a different wire shape.

// RepairFiles is the project the editing scenarios start from. pricing.py
// indents with tabs and contains the same return statement twice, so an edit
// must carry exact whitespace and enough context to be unique.
func RepairFiles() map[string]string {
	return map[string]string{
		"app/pricing.py": `"""Preisberechnung für den Shop – Grüße aus Zürich."""

VAT_RATE = 0.077  # Mehrwertsteuer 7,7 %


def net_total(items):
	total = 0
	for item in items:
		total += item["price"] * item["qty"]
	return round(total, 2)


def gross_total(items):
	total = net_total(items) * (1 + VAT_RATE)
	return round(total, 2)


def label(amount):
	return f"CHF {amount:.2f}"
`,
		"app/legacy_rates.txt": "2024: 0.077\n2023: 0.077\n",
		"README.md":            "# Shop pricing\n\nStatus: draft\n",
	}
}

const repairTask = `The project is in /workspace. Make exactly these changes:
1. In app/pricing.py set the VAT line to exactly: VAT_RATE = 0.081  # Mehrwertsteuer 8,1 %
2. In app/pricing.py, only in the function gross_total, replace "return round(total, 2)" with "return round(total * 20) / 20". The same line in net_total must stay unchanged.
3. In app/pricing.py, in the function label, replace the "CHF " prefix with the euro sign, so it returns f"€ {amount:.2f}".
4. Create CHANGELOG.md in the project root containing exactly one line: - MWST 8,1 % und Rundung auf 5 Rappen (Grüße aus Zürich)
The file is indented with tabs; keep every tab and every other line exactly as it is.`

// EditorPrompt is for the Messages text editor: it can view files itself.
const EditorPrompt = repairTask + "\nUse the str_replace_based_edit_tool: view the file first, then edit it. When you are done, reply with only DONE."

// PatchPrompt is for the typed Responses apply_patch tool, which cannot read
// files, so a read-only shell is available.
const PatchPrompt = repairTask + "\nUse the shell tool only to read files (cat, ls, grep, sed -n); it cannot write. Make every change with the apply_patch tool. When you are done, reply with only DONE."

// FreeformPrompt adds operations only the freeform patch can express in one
// call: a deletion and a rename with an edit.
const FreeformPrompt = repairTask + `
5. Delete app/legacy_rates.txt.
6. Move README.md to docs/README.md and change its line "Status: draft" to "Status: released".
Use the shell tool only to read files (cat, ls, grep, sed -n); it cannot write. Make all six changes with a single apply_patch call containing one complete patch. When you are done, reply with only DONE.`

// RotationPrompt asks for one change per tool call so that a loop that
// switches backends every round needs several rounds.
const RotationPrompt = "Work step by step and make only one change per tool call, verifying each change before the next.\n"

func lines(content string) []string {
	return strings.Split(strings.TrimSuffix(content, "\n"), "\n")
}

// RequireRepaired checks the four edits of the repair task, including that
// tabs, Unicode and the untouched duplicate line survived.
func RequireRepaired(t *testing.T, label string, w *Workspace) {
	t.Helper()

	pricing, ok := w.File("app/pricing.py")
	if !ok {
		t.Errorf("[%s] app/pricing.py is missing: %v", label, w.Paths())
		return
	}
	got := lines(pricing)
	if got[0] != `"""Preisberechnung für den Shop – Grüße aus Zürich."""` {
		t.Errorf("[%s] header line changed: %q", label, got[0])
	}
	vat := false
	for _, line := range got {
		if strings.Join(strings.Fields(line), " ") == "VAT_RATE = 0.081 # Mehrwertsteuer 8,1 %" {
			vat = true
		}
		if strings.HasPrefix(line, " ") {
			t.Errorf("[%s] indentation changed to spaces: %q", label, line)
		}
	}
	if !vat || strings.Contains(pricing, "0.077") {
		t.Errorf("[%s] VAT line not updated:\n%s", label, pricing)
	}
	net := strings.Index(pricing, "def net_total")
	gross := strings.Index(pricing, "def gross_total")
	old := strings.Index(pricing, "\treturn round(total, 2)\n")
	updated := strings.Index(pricing, "\treturn round(total * 20) / 20\n")
	if strings.Count(pricing, "\treturn round(total, 2)\n") != 1 || old < net || old > gross {
		t.Errorf("[%s] net_total must keep its rounding:\n%s", label, pricing)
	}
	if strings.Count(pricing, "\treturn round(total * 20) / 20\n") != 1 || updated < gross {
		t.Errorf("[%s] gross_total rounding not updated:\n%s", label, pricing)
	}
	if strings.Count(pricing, "\treturn f\"€ {amount:.2f}\"\n") != 1 || strings.Contains(pricing, "CHF") {
		t.Errorf("[%s] label not updated to the euro sign:\n%s", label, pricing)
	}
	if !strings.Contains(pricing, "\tfor item in items:\n\t\ttotal += item[\"price\"] * item[\"qty\"]\n") {
		t.Errorf("[%s] untouched lines changed:\n%s", label, pricing)
	}

	changelog, ok := w.File("CHANGELOG.md")
	if want := "- MWST 8,1 % und Rundung auf 5 Rappen (Grüße aus Zürich)"; !ok || strings.TrimSpace(changelog) != want {
		t.Errorf("[%s] CHANGELOG.md = %q (exists %v), want %q", label, changelog, ok, want)
	}
}

// RequireFreeformRepaired also checks the deletion and the rename.
func RequireFreeformRepaired(t *testing.T, label string, w *Workspace) {
	t.Helper()

	RequireRepaired(t, label, w)
	if _, ok := w.File("app/legacy_rates.txt"); ok {
		t.Errorf("[%s] app/legacy_rates.txt was not deleted", label)
	}
	if _, ok := w.File("README.md"); ok {
		t.Errorf("[%s] README.md was not moved", label)
	}
	if readme, ok := w.File("docs/README.md"); !ok || !strings.Contains(readme, "Status: released") || strings.Contains(readme, "draft") || !strings.HasPrefix(readme, "# Shop pricing") {
		t.Errorf("[%s] docs/README.md = %q (exists %v)", label, readme, ok)
	}
}

// InvestigationFiles hides two facts behind a missing path: the
// configuration moved and has two sections with a port each.
func InvestigationFiles() map[string]string {
	var log strings.Builder
	levels := []string{"INFO", "ERROR", "WARN", "INFO", "INFO", "ERROR", "INFO", "WARN", "ERROR", "INFO", "INFO", "ERROR", "INFO", "WARN", "INFO", "ERROR", "INFO"}
	for i, level := range levels {
		log.WriteString("2026-12-14T09:" + twoDigits(i) + ":00Z " + level + " worker-" + twoDigits(i%3) + ": batch " + twoDigits(i) + " processed\n")
	}
	return map[string]string{
		"config/app.ini":   "[cache]\nport = 6379\n\n[server]\nhost = 0.0.0.0\nport = 8437\n",
		"config/README.md": "Settings moved from settings.ini to app.ini in December.\n",
		"logs/error.log":   log.String(),
		"README.md":        "# Worker\n",
	}
}

func twoDigits(n int) string {
	return string([]byte{byte('0' + n/10%10), byte('0' + n%10)})
}

const InvestigationPrompt = "The service in /workspace reads its settings from config/settings.ini. " +
	"First run exactly `cat config/settings.ini`. If that fails, find the current settings file in the config directory. " +
	"Report the port of the [server] section and the number of lines in logs/error.log whose log level is ERROR. " +
	"Use only ls, cat, grep and wc, one command per tool call. " +
	"Reply with only PORT=<port> ERRORS=<count>."

func RequireInvestigation(t *testing.T, label, answer string) {
	t.Helper()

	if !strings.Contains(answer, "PORT=8437") || !strings.Contains(answer, "ERRORS=5") {
		t.Errorf("[%s] answer %q, want PORT=8437 ERRORS=5", label, answer)
	}
}

// Tool search: two facts behind deferred tools in a catalog of lookalikes.

const SearchPrompt = "What is the loyalty tier of customer C-1042, and when is parcel PX-5531 expected to arrive? " +
	"The tools you need are not loaded yet: search for them first, then call them. " +
	"Reply with only TIER=<tier> ETA=<date>."

type SearchTool struct {
	Namespace, Name, Description, Param string
}

// SearchCatalog lists namespaced tools. Only two of them answer the question.
func SearchCatalog() []SearchTool {
	return []SearchTool{
		{"crm", "get_customer", "Get a customer's contact profile: name, email and phone.", "customer_id"},
		{"crm", "get_customer_tier", "Get the loyalty program tier of a customer.", "customer_id"},
		{"crm", "list_customer_orders", "List the orders placed by a customer.", "customer_id"},
		{"crm", "update_customer_email", "Change a customer's email address.", "customer_id"},
		{"crm", "get_customer_notes", "Read the support notes recorded for a customer.", "customer_id"},
		{"billing", "get_invoice", "Get an invoice by its number.", "invoice_id"},
		{"billing", "refund_invoice", "Refund a paid invoice.", "invoice_id"},
		{"billing", "get_payment_status", "Get the payment status of an invoice.", "invoice_id"},
		{"billing", "list_overdue_invoices", "List overdue invoices of a customer.", "customer_id"},
		{"shipping", "track_parcel", "Track a parcel: current location and expected delivery date.", "parcel_id"},
		{"shipping", "create_return_label", "Create a return label for a parcel.", "parcel_id"},
		{"shipping", "list_carriers", "List the carriers available for a destination country.", "country"},
		{"shipping", "get_shipping_rates", "Get shipping rates for a destination country.", "country"},
		{"inventory", "get_stock_level", "Get the stock level of a product.", "sku"},
		{"inventory", "reserve_stock", "Reserve stock of a product for an order.", "sku"},
		{"inventory", "list_warehouses", "List warehouses in a region.", "region"},
		{"calendar", "list_events", "List calendar events on a date.", "date"},
		{"calendar", "create_event", "Create a calendar event.", "title"},
		{"hr", "get_employee", "Get an employee record.", "employee_id"},
		{"hr", "list_holidays", "List public holidays for a country.", "country"},
	}
}

// SearchResult answers a catalog call. It reports whether the call was one
// of the two the question needs.
func SearchResult(name, arguments string) (string, bool) {
	var args map[string]any
	json.Unmarshal([]byte(arguments), &args)
	value := func(key string) string {
		s, _ := args[key].(string)
		return s
	}
	switch strings.TrimPrefix(strings.TrimPrefix(name, "crm_"), "shipping_") {
	case "get_customer_tier":
		if value("customer_id") == "C-1042" {
			return `{"customer_id":"C-1042","tier":"platinum"}`, true
		}
		return `{"error":"unknown customer"}`, false
	case "track_parcel":
		if value("parcel_id") == "PX-5531" {
			return `{"parcel_id":"PX-5531","location":"Basel hub","expected_delivery":"2026-12-18"}`, true
		}
		return `{"error":"unknown parcel"}`, false
	case "get_customer":
		return `{"customer_id":"C-1042","name":"Mara Keller","email":"mara@example.com"}`, false
	}
	return `{"error":"this tool does not have the requested information"}`, false
}

func RequireSearchAnswer(t *testing.T, label, answer string) {
	t.Helper()

	lower := strings.ToLower(answer)
	if !strings.Contains(lower, "platinum") || !strings.Contains(answer, "2026-12-18") {
		t.Errorf("[%s] answer %q, want TIER=platinum ETA=2026-12-18", label, answer)
	}
}

// Custom tools: a regex grammar and freeform text that is itself JSON.

const CustomPrompt = "Look up order 482913 with order_lookup, then use send_note to send the customer a note. " +
	"The note input must be exactly a compact JSON object with the keys order and tracking, for example " +
	`{"order":"ORD-000000","tracking":"AB-12"}` + ", using the order number and the tracking code from the lookup. " +
	"If a tool fails, retry it once. When the note has been sent, reply with only SENT."

const OrderLookupResult = "Order ORD-482913: shipped on 2026-12-12. Carrier note: «Zustellung Dienstag». Tracking code: ZX-77-ÆØ."

// RequireNote checks the freeform JSON text the client received.
func RequireNote(t *testing.T, label, input string) {
	t.Helper()

	var note map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(input)), &note); err != nil {
		t.Errorf("[%s] send_note input is not the JSON object as raw text: %q (%v)", label, input, err)
		return
	}
	if note["order"] != "ORD-482913" || note["tracking"] != "ZX-77-ÆØ" {
		t.Errorf("[%s] send_note input %q lost the order or the Unicode tracking code", label, input)
	}
}
