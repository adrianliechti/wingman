package claudecode

import (
	"context"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/test/harness/clitools"
	"github.com/adrianliechti/wingman/test/harness/cliweb"
)

type trailingSignatureCompleter struct{}

func (trailingSignatureCompleter) Complete(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		for _, content := range []provider.Content{
			provider.TextContent("WINGMAN_"),
			provider.TextContent("E2E_OK"),
			provider.ReasoningContent(provider.Reasoning{ID: "gemsig_fixture", Signature: "opaque-state"}),
		} {
			if !yield(&provider.Completion{
				Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{content}},
				Usage:   &provider.Usage{InputTokens: 10, OutputTokens: 5},
			}, nil) {
				return
			}
		}
	}
}

// Reproduce Gemini's trailing signature through the real Wingman handler and
// installed Claude Code without a network call to a model provider.
func TestClaudeCodeOfflineTrailingSignature(t *testing.T) {
	binary := claudeBinary(t, false)
	const model = "claude-sonnet-4-6"
	endpoint := clitools.Gateway(t, model, trailingSignatureCompleter{})
	answer, exchanges, _ := runClaude(t, binary, endpoint, model, "Reply with WINGMAN_E2E_OK.", "", "")
	if answer != "WINGMAN_E2E_OK" {
		t.Errorf("trailing signature displaced the answer: %q", answer)
	}
	checkExchanges(t, exchanges, model)
}

func TestClaudeCodeOfflineWebSearch(t *testing.T) {
	binary := claudeBinary(t, false)
	const model = "claude-sonnet-5-5"
	for _, tc := range []struct{ name, want, block string }{{"success", "SAPPHIRE", "web_search_result"}, {"error", "AMBER", "web_search_tool_result_error"}} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := cliweb.New(t, model, tc.name == "error")
			answer, exchanges, _ := runClaudeWithOptions(t, binary, endpoint, model, "Use WebSearch for orchid and report the receipt.", "WebSearch", "", claudeRunOptions{webTools: true})
			names := checkExchanges(t, exchanges, model)
			if answer != tc.want || !slices.Contains(names, "WebSearch") {
				t.Errorf("got %q with tools %v", answer, names)
			}
			if !slices.ContainsFunc(exchanges, func(x exchange) bool {
				return strings.Contains(x.Request, `"web_search_`) && strings.Contains(x.Response, `"server_tool_use"`) && strings.Contains(x.Response, `"`+tc.block+`"`)
			}) {
				t.Error("missing nested hosted search exchange")
			}
		})
	}
}
