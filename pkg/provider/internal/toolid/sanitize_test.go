package toolid

import (
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestSanitize(t *testing.T) {
	tests := []struct {
		name  string
		value string
		max   int
		want  string
	}{
		{name: "plain id untouched", value: "toolu_01ABC", max: 64, want: "toolu_01ABC"},
		{name: "gemini composite cut at separator", value: "abc123::get_time::c2ln", max: 64, want: "abc123"},
		{name: "invalid runes replaced", value: "functions.Bash:0", max: 64, want: "functions_Bash_0"},
		{name: "truncated to max", value: strings.Repeat("a", 80), max: 64, want: strings.Repeat("a", 64)},
		{name: "leading separator kept as runes", value: "::name", max: 64, want: "__name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Sanitize(tt.value, tt.max); got != tt.want {
				t.Errorf("Sanitize(%q, %d) = %q, want %q", tt.value, tt.max, got, tt.want)
			}
		})
	}
}

func TestMessagesKeepCollidingCallsDistinct(t *testing.T) {
	prefix := strings.Repeat("a", 128)
	raw := []string{"task.1", "task_1", "task_1_2", prefix + "a", prefix + "b", "id::a::sig", "id::b::sig"}
	var history []provider.Message
	for _, id := range raw {
		history = append(history, provider.Message{Content: []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: id})}}, provider.ToolMessage(id, "ok"))
	}
	for _, limit := range []int{64, 128} {
		wire := Messages(history, limit)
		seen := map[string]bool{}
		for i, id := range raw {
			call := wire[i*2].Content[0].ToolCall.ID
			result := wire[i*2+1].Content[0].ToolResult.ID
			if seen[call] || len(call) > limit || result != call {
				t.Fatalf("limit=%d: input %q became call %q, result %q", limit, id, call, result)
			}
			if history[i*2].Content[0].ToolCall.ID != id || history[i*2+1].Content[0].ToolResult.ID != id {
				t.Fatal("modified original history")
			}
			seen[call] = true
		}
	}
}
