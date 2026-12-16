package codex

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/adrianliechti/wingman/test/hardtest"
	"github.com/adrianliechti/wingman/test/harness/clitools"
)

func TestCodexOfflineAdapter(t *testing.T) {
	binary := codexBinary(t, false)
	for _, backend := range []string{clitools.Responses, "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-luna", clitools.Messages} {
		t.Run(backend, func(t *testing.T) {
			model := backend
			if backend == clitools.Messages {
				// Preserve Codex's code-mode catalog when routing to Messages.
				model = clitools.Responses
			}
			marker := rand.Text()
			read := `text(await tools.exec_command({cmd:"cat input.txt output.txt"}))`
			patch := "*** Begin Patch\n*** Update File: output.txt\n@@\n-REPLACE_ME\n+" + marker + "\n*** End Patch\n"
			edit := fmt.Sprintf(`await tools.apply_patch(%q)
text(await tools.exec_command({cmd:"cat output.txt"}))`, patch)
			call := func(id, script string) []clitools.Call {
				return []clitools.Call{{ID: id, Namespace: "functions", Name: "exec", Args: map[string]string{"input": script}, Evidence: marker}}
			}
			script := clitools.Script{Model: backend, Turns: [][]clitools.Call{call("read", read), call("patch", edit)}}
			endpoint := script.Start(t, model)
			opts := codexRunOptions{nativeCatalog: true, effort: "xhigh", maxRequests: 3}
			got, exchanges, dir, _ := runCodexWithOptions(t, binary, endpoint, model, "Copy input.txt to output.txt with a patch.", marker+"\n", opts)
			names := checkExchanges(t, exchanges, model)
			data, err := os.ReadFile(filepath.Join(dir, "output.txt"))
			if err != nil || string(data) != marker+"\n" || !names["exec"] || !got.Read || !got.Edited || got.Answer != clitools.Answer {
				t.Errorf("missing read, patch or completion: %+v, output %q (%v)", got, data, err)
			}
		})
	}
}

func TestCodexOfflineParallelReadsAndImage(t *testing.T) {
	binary := codexBinary(t, false)
	a, b := rand.Text(), rand.Text()
	opts := codexRunOptions{maxRequests: 3, setup: func(t *testing.T, dir string) {
		writeArtifact(t, filepath.Join(dir, "a.txt"), []byte(a+"\n"))
		writeArtifact(t, filepath.Join(dir, "b.txt"), []byte(b+"\n"))
		writeArtifact(t, filepath.Join(dir, "sample.png"), hardtest.RedSquarePNG())
	}}
	reads := []clitools.Call{
		{ID: "read_a", Name: "exec_command", Args: map[string]string{"cmd": "cat a.txt"}, Evidence: a},
		{ID: "read_b", Name: "exec_command", Args: map[string]string{"cmd": "cat b.txt"}, Evidence: b},
	}
	image := []clitools.Call{{ID: "image", Name: "view_image", Args: map[string]string{"path": "sample.png"}, Evidence: "data:image/"}}
	script := clitools.Script{Model: clitools.Responses, Turns: [][]clitools.Call{reads, image}}
	endpoint := script.Start(t, clitools.Responses)
	got, exchanges, _, _ := runCodexWithOptions(t, binary, endpoint, clitools.Responses, "Read both text files in parallel and inspect sample.png.", "", opts)
	tools := checkExchanges(t, exchanges, clitools.Responses)
	requireParallelReads(t, exchanges)
	if !tools["view_image"] || !got.Read || got.Answer != clitools.Answer {
		t.Errorf("expected both reads and an image: %+v %v", got, tools)
	}
}
