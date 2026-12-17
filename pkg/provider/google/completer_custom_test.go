package google

import (
	"encoding/json/v2"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
)

func TestComplete_CustomToolUnwrapsStreamedInput(t *testing.T) {
	source := "print(\"alpha — beta\")\n"
	arguments := custom.Wrap(source)
	events := []string{createdEvent, `{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"c1","name":"scripts_run_python","arguments":{}}}`}
	for _, fragment := range []string{arguments[:8], arguments[8:]} {
		data, _ := json.Marshal(map[string]any{"event_type": "step.delta", "index": 0, "delta": map[string]any{"type": "arguments_delta", "arguments": fragment}})
		events = append(events, string(data))
	}
	events = append(events, `{"event_type":"step.stop","index":0}`, `{"event_type":"interaction.completed","interaction":{"id":"r1","status":"requires_action"}}`)
	options := &provider.CompleteOptions{Tools: []provider.Tool{{Name: "scripts", Tools: []provider.Tool{{Name: "run_python", Kind: provider.ToolKindCustom}}}}}
	deltas, err := completeAll(t, interactionEvents(events...), options)
	if err != nil {
		t.Fatal(err)
	}
	result := accumulated(deltas)
	calls := result.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Kind != provider.ToolKindCustom || calls[0].Name != "run_python" || calls[0].Namespace != "scripts" || calls[0].Arguments != source {
		t.Fatalf("custom input lost: %+v", calls)
	}
}
