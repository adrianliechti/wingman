package claudecode

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/adrianliechti/wingman/test/hardtest"
	"github.com/adrianliechti/wingman/test/harness/clitools"
)

func TestClaudeCodeOfflineAdapter(t *testing.T) {
	binary := claudeBinary(t, false)
	for _, backend := range []string{clitools.Responses, clitools.Messages} {
		t.Run(backend, func(t *testing.T) {
			marker := rand.Text()
			reads := []clitools.Call{
				{ID: "read_source", Name: "Read", Args: map[string]string{"file_path": "input.txt"}, Evidence: marker},
				{ID: "read_destination", Name: "Read", Args: map[string]string{"file_path": "output.txt"}, Evidence: "REPLACE_ME"},
				{ID: "read_image", Name: "Read", Args: map[string]string{"file_path": "sample.png"}, Evidence: "image/"},
			}
			// A stale edit must reach the backend as an error before it retries.
			stale := []clitools.Call{{ID: "stale", Name: "Edit", Args: map[string]string{"file_path": "output.txt", "old_string": "MISSING", "new_string": marker}, Failed: true, Evidence: "MISSING"}}
			edit := []clitools.Call{{ID: "edit", Name: "Edit", Args: map[string]string{"file_path": "output.txt", "old_string": "REPLACE_ME", "new_string": marker}, Evidence: "output.txt"}}
			script := clitools.Script{Model: backend, Turns: [][]clitools.Call{reads, stale, edit}}
			endpoint := script.Start(t, clitools.Messages)
			opts := claudeRunOptions{defaultTools: true, allowedTools: "Read,Edit", effort: "high", maxTurns: 4, setup: func(t *testing.T, dir string) {
				writeArtifact(t, filepath.Join(dir, "sample.png"), hardtest.RedSquarePNG())
			}}
			answer, exchanges, dir := runClaudeWithOptions(t, binary, endpoint, clitools.Messages, "Copy input.txt to output.txt with Edit.", "", marker+"\n", opts)
			names := checkExchanges(t, exchanges, clitools.Messages)
			data, err := os.ReadFile(filepath.Join(dir, "output.txt"))
			if err != nil || string(data) != marker+"\n" || !slices.Equal(names, []string{"Edit", "Read"}) || answer != clitools.Answer {
				t.Errorf("missing read, edit or completion: %q tools %v, output %q (%v)", answer, names, data, err)
			}
		})
	}
}
