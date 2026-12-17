package hardtest

import (
	"bytes"
	"image"
	"image/png"
	"strings"
	"testing"
)

const vatDiff = "@@\n-VAT_RATE = 0.077  # Mehrwertsteuer 7,7 %\n+VAT_RATE = 0.081  # Mehrwertsteuer 8,1 %\n" +
	"@@ def gross_total(items):\n \ttotal = net_total(items) * (1 + VAT_RATE)\n-\treturn round(total, 2)\n+\treturn round(total * 20) / 20\n" +
	"@@ def label(amount):\n-\treturn f\"CHF {amount:.2f}\"\n+\treturn f\"€ {amount:.2f}\"\n"

const changelog = "- MWST 8,1 % und Rundung auf 5 Rappen (Grüße aus Zürich)"

func TestRepairThroughEachTool(t *testing.T) {
	t.Run("apply_patch", func(t *testing.T) {
		w := NewWorkspace(RepairFiles())
		if _, err := w.ApplyOperation(map[string]any{"type": "update_file", "path": "app/pricing.py", "diff": vatDiff}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.ApplyOperation(map[string]any{"type": "create_file", "path": "/workspace/CHANGELOG.md", "diff": "+" + changelog + "\n"}); err != nil {
			t.Fatal(err)
		}
		RequireRepaired(t, "apply_patch", w)
	})

	t.Run("freeform", func(t *testing.T) {
		w := NewWorkspace(RepairFiles())
		patch := "*** Begin Patch\n*** Update File: app/pricing.py\n" + vatDiff +
			"*** Add File: CHANGELOG.md\n+" + changelog + "\n" +
			"*** Delete File: app/legacy_rates.txt\n" +
			"*** Update File: README.md\n*** Move to: docs/README.md\n@@\n-Status: draft\n+Status: released\n*** End Patch"
		if _, err := w.ApplyEnvelope(patch); err != nil {
			t.Fatal(err)
		}
		RequireFreeformRepaired(t, "freeform", w)

		if _, err := w.ApplyEnvelope("*** Begin Patch\n*** Add File: x.txt\n+x\n*** Delete File: missing.txt\n*** End Patch"); err == nil {
			t.Fatal("a failing operation must reject the whole patch")
		}
		if _, ok := w.File("x.txt"); ok {
			t.Fatal("a rejected patch changed the workspace")
		}
	})

	t.Run("editor", func(t *testing.T) {
		w := NewWorkspace(RepairFiles())
		view, failed := w.Edit(map[string]any{"command": "view", "path": "/workspace/app/pricing.py", "view_range": []any{1.0, 3.0}})
		if failed || !strings.Contains(view, "     3\tVAT_RATE") || strings.Contains(view, "def") {
			t.Fatalf("view: %q", view)
		}
		out, failed := w.Edit(map[string]any{"command": "str_replace", "path": "/workspace/app/pricing.py", "old_str": "\treturn round(total, 2)", "new_str": "x"})
		if !failed || !strings.Contains(out, "Multiple occurrences") || !strings.Contains(out, "[10 15]") {
			t.Fatalf("ambiguous replace: %q", out)
		}
		for _, edit := range []map[string]any{
			{"command": "str_replace", "old_str": "0.077  # Mehrwertsteuer 7,7 %", "new_str": "0.081  # Mehrwertsteuer 8,1 %"},
			{"command": "str_replace", "old_str": "(1 + VAT_RATE)\n\treturn round(total, 2)", "new_str": "(1 + VAT_RATE)\n\treturn round(total * 20) / 20"},
			{"command": "str_replace", "old_str": `f"CHF {`, "new_str": `f"€ {`},
		} {
			edit["path"] = "/workspace/app/pricing.py"
			if out, failed := w.Edit(edit); failed {
				t.Fatal(out)
			}
		}
		if out, failed := w.Edit(map[string]any{"command": "create", "path": "/workspace/CHANGELOG.md", "file_text": changelog + "\n"}); failed {
			t.Fatal(out)
		}
		if out, failed := w.Edit(map[string]any{"command": "create", "path": "/workspace/CHANGELOG.md", "file_text": "x"}); !failed {
			t.Fatalf("create must not overwrite: %q", out)
		}
		RequireRepaired(t, "editor", w)

		if out, failed := w.Edit(map[string]any{"command": "insert", "path": "README.md", "insert_line": 1.0, "insert_text": "inserted"}); failed {
			t.Fatal(out)
		}
		if readme, _ := w.File("README.md"); readme != "# Shop pricing\ninserted\n\nStatus: draft\n" {
			t.Fatalf("insert: %q", readme)
		}
	})
}

func TestShell(t *testing.T) {
	w := NewWorkspace(InvestigationFiles())
	for _, c := range []struct {
		command, stdout string
		exit            int
	}{
		{"cat config/settings.ini", "", 1},
		{"ls config", "README.md\napp.ini\n", 0},
		{"grep -c ERROR logs/error.log", "5\n", 0},
		{`grep -n "port" config/app.ini`, "2:port = 6379\n6:port = 8437\n", 0},
		{"cat logs/error.log | grep ' ERROR ' | wc -l", "5\n", 0},
		{"sed -n '5,6p' config/app.ini", "host = 0.0.0.0\nport = 8437\n", 0},
		{"cat missing.txt 2>/dev/null || echo fallback", "fallback\n", 0},
		{"cd config && cat app.ini | head -n 1 && pwd", "[cache]\n/workspace/config\n", 0},
		{"export NAME=world; echo \"hello $NAME\"", "hello world\n", 0},
		{"echo x > out.txt", "", 1},
		{"python3 -c 'print(1)'", "", 127},
		{"find . -name '*.ini'", "config/app.ini\n", 0},
		{"wc -l logs/error.log", "17 logs/error.log\n", 0},
	} {
		w.cwd = ""
		got := w.Run(c.command)
		if got.Stdout != c.stdout || got.ExitCode != c.exit {
			t.Errorf("%s: got %q (stderr %q, exit %d), want %q exit %d", c.command, got.Stdout, got.Stderr, got.ExitCode, c.stdout, c.exit)
		}
	}
	if got := w.Exec([]string{"bash", "-lc", "grep -c ERROR logs/error.log"}, "", nil); got.Stdout != "5\n" {
		t.Errorf("bash -lc: %+v", got)
	}
	if got := w.Exec([]string{"cat", "app.ini"}, "/workspace/config", nil); !strings.Contains(got.Stdout, "8437") {
		t.Errorf("argv with working directory: %+v", got)
	}
}

func TestScreen(t *testing.T) {
	s := NewScreen()
	for _, action := range []map[string]any{
		{"type": "screenshot"},
		{"type": "click", "x": 500.0, "y": 300.0, "button": "left"},
		{"action": "type", "text": "ORCHID"},
		{"type": "keypress", "keys": []any{"ENTER"}},
	} {
		if err := s.Act(action); err != nil {
			t.Fatal(err)
		}
	}
	RequireComputerOutcome(t, "screen", s, "Purple.")
	img, err := png.Decode(bytes.NewReader(s.PNG()))
	if err != nil || img.Bounds() != image.Rect(0, 0, 1024, 768) {
		t.Fatalf("screenshot: %v %v", err, img.Bounds())
	}
	if r, g, b, _ := img.At(512, 360).RGBA(); r>>8 != 130 || g>>8 != 0 || b>>8 != 170 {
		t.Fatalf("clicked square color %d %d %d", r>>8, g>>8, b>>8)
	}
}
