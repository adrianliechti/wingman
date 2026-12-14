package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// Mistral reasoning models stream delta.content as a list of chunks while
// thinking; the transition list can already carry answer text (shapes
// captured from api.mistral.ai on 2026-12-12).
func TestCompleteContentChunks(t *testing.T) {
	for _, tt := range []struct {
		name   string
		deltas []string
	}{
		{"transition list", []string{
			`[{"type":"thinking","thinking":[{"type":"text","text":"The user wants"}]}]`,
			`[{"type":"thinking","thinking":[{"type":"text","text":" a reply."}]},{"type":"text","text":"Mistral"}]`,
			`" test OK"`,
		}},
		{"answer only in list", []string{
			`[{"type":"thinking","thinking":[{"type":"text","text":"Simple."}]}]`,
			`[{"type":"thinking","thinking":[]},{"type":"text","text":"Mistral test OK"}]`,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, content := range tt.deltas {
					fmt.Fprintf(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", content)
				}
				fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()

			c, err := NewCompleter(server.URL, "mistral-medium-3-5", WithToken("test"))
			if err != nil {
				t.Fatal(err)
			}

			var acc provider.CompletionAccumulator
			for delta, err := range c.Complete(context.Background(), []provider.Message{provider.UserMessage("hi")}, nil) {
				if err != nil {
					t.Fatal(err)
				}
				acc.Add(*delta)
			}

			if text := acc.Result().Message.Text(); text != "Mistral test OK" {
				t.Fatalf("text = %q, want %q", text, "Mistral test OK")
			}
		})
	}
}
