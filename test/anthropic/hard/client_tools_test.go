package hard_test

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/test/anthropic"
	"github.com/adrianliechti/wingman/test/hardtest"
	"github.com/adrianliechti/wingman/test/harness"
)

// Client tool scenarios run complete agent loops with the text editor, bash,
// computer and regex tool search. The client executes every call against the
// simulated workspace, shell and screen in hardtest, so a translation defect
// shows up as a wrong file or answer. Each loop runs on the reference and on
// Wingman with every backend, where the client tools travel as ordinary
// functions; the rotation scenario switches backends on every round.

var (
	textEditorTool = map[string]any{"type": "text_editor_20250728", "name": "str_replace_based_edit_tool"}
	bashTool       = map[string]any{"type": "bash_20250124", "name": "bash"}
	computerTool   = map[string]any{"type": "computer_20251124", "name": "computer", "display_width_px": 1024, "display_height_px": 768}
	computerSet    = map[string]any{"type": "computer_toolset_20260801"}
)

type messagesLoop struct {
	workspace *hardtest.Workspace
	screen    *hardtest.Screen

	// rejectEdits fails that many str_replace commands without applying them.
	rejectEdits int

	calls    map[string]int
	failures int
	parallel int
	content  []any
	events   []*harness.SSEEvent
}

func newMessagesLoop(files map[string]string) *messagesLoop {
	return &messagesLoop{workspace: hardtest.NewWorkspace(files), screen: hardtest.NewScreen(), calls: map[string]int{}}
}

func clientToolRequest(prompt string, tools ...any) map[string]any {
	return map[string]any{"max_tokens": 8192, "tools": tools, "messages": user(prompt)}
}

// runMessagesLoop answers every tool_use and replays the content verbatim,
// thinking and server tool blocks included, until the model ends its turn.
// Rounds alternate between JSON and SSE. With several models the backend
// changes every round.
func runMessagesLoop(t *testing.T, h *anthropic.Harness, tg target, models []string, body map[string]any, loop *messagesLoop) string {
	t.Helper()

	messages := append([]any{}, body["messages"].([]any)...)
	for round := range 12 {
		request := maps.Clone(body)
		request["messages"] = messages
		current := tg
		if len(models) > 0 {
			current.model = models[round%len(models)]
		}
		stream := round%2 == 1
		r := runMessageRound(t, h, current, request, stream)
		if stream {
			anthropic.ValidateMessageStream(t, r.events)
			requireBalancedBlocks(t, tg.label, r.events)
		}
		content := r.content()
		loop.content = append(loop.content, content...)
		loop.events = append(loop.events, r.events...)
		requireSignedThinking(t, tg.label, content)

		results := loop.answer(t, tg.label, content)
		t.Logf("[%s] round %d on %s (stream=%t, stop=%v): %s", tg.label, round+1, current.model, stream, r.response["stop_reason"], summarizeBlocks(content))
		messages = append(messages, map[string]any{"role": "assistant", "content": content})
		stop := r.response["stop_reason"]
		switch {
		case len(results) > 0:
			if stop != "tool_use" {
				t.Errorf("[%s] round %d: stop_reason %v with tool_use blocks", tg.label, round+1, stop)
			}
			messages = append(messages, map[string]any{"role": "user", "content": results})
		case stop == "pause_turn":
			continue
		case stop == "end_turn":
			return messageText(r.response)
		default:
			t.Fatalf("[%s] round %d ended with stop_reason %v and no tool_use", tg.label, round+1, stop)
		}
	}

	t.Fatalf("[%s] client tool loop did not finish within 12 rounds", tg.label)
	return ""
}

func summarizeBlocks(content []any) string {
	var parts []string
	for _, raw := range content {
		block, _ := raw.(map[string]any)
		kind, _ := block["type"].(string)
		switch kind {
		case "tool_use", "server_tool_use":
			input, _ := json.Marshal(block["input"])
			kind += fmt.Sprintf("(%v %s)", block["name"], input)
		case "text":
			kind += fmt.Sprintf("(%q)", block["text"])
		}
		parts = append(parts, kind)
	}
	return strings.Join(parts, ", ")
}

func (l *messagesLoop) answer(t *testing.T, label string, content []any) []any {
	t.Helper()

	var results []any
	for _, raw := range content {
		block, _ := raw.(map[string]any)
		if block["type"] != "tool_use" {
			continue
		}
		id, _ := block["id"].(string)
		name, _ := block["name"].(string)
		input, ok := block["input"].(map[string]any)
		if id == "" || !ok {
			t.Fatalf("[%s] tool_use without id or object input: %v", label, block)
		}
		l.calls[name]++

		result := map[string]any{"type": "tool_result", "tool_use_id": id}
		fail := func(text string) {
			l.failures++
			result["is_error"], result["content"] = true, text
		}
		// A toolset member names the action, and its result names the toolset.
		if toolset, _ := block["toolset_name"].(string); toolset != "" {
			result["toolset_name"] = toolset
			if toolset != "computer" {
				t.Fatalf("[%s] unexpected toolset %q", label, toolset)
			}
			input = maps.Clone(input)
			input["action"], name = name, "computer"
		}
		switch name {
		case "str_replace_based_edit_tool":
			if input["command"] == "str_replace" && l.rejectEdits > 0 {
				l.rejectEdits--
				fail(fmt.Sprintf("%v was modified on disk after it was viewed. View it again before editing.", input["path"]))
				break
			}
			text, failed := l.workspace.Edit(input)
			if failed {
				fail(text)
			} else {
				result["content"] = text
			}

		case "bash":
			if input["restart"] == true {
				result["content"] = "tool has been restarted."
				break
			}
			command, _ := input["command"].(string)
			out := l.workspace.Run(command)
			text := out.Output()
			if text == "" {
				text = "(no output)"
			}
			if out.ExitCode != 0 {
				fail(fmt.Sprintf("%s\n(exit code %d)", text, out.ExitCode))
			} else {
				result["content"] = text
			}

		case "computer":
			if err := l.screen.Act(input); err != nil {
				fail(err.Error())
				break
			}
			result["content"] = []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": l.screen.Base64()}}}

		default:
			arguments, _ := json.Marshal(input)
			result["content"], _ = hardtest.SearchResult(name, string(arguments))
		}
		results = append(results, result)
	}
	l.parallel = max(l.parallel, len(results))
	return results
}

// messagesToolTargets runs a scenario once on the reference and then on
// Wingman with every configured backend. Wingman's block and event fields are
// compared with the reference loop's.
func messagesToolTargets(t *testing.T, h *anthropic.Harness, reference bool, run func(t *testing.T, tg target) *messagesLoop) {
	h.Client.Timeout = 3 * time.Minute

	var want *messagesLoop
	if reference {
		t.Run("anthropic", func(t *testing.T) {
			want = run(t, target{"anthropic", h.Anthropic, h.ReferenceModel})
		})
	}
	for _, model := range anthropic.DefaultModels() {
		t.Run(model.Name, func(t *testing.T) {
			h.RequireConfigured(t, model.Name)
			got := run(t, target{"wingman", h.Wingman, model.Name})
			if want == nil || got == nil {
				return
			}
			referenceBlocks, actualBlocks := blockFields(want.content), blockFields(got.content)
			for kind, fields := range referenceBlocks {
				if actual, ok := actualBlocks[kind]; ok {
					compareFieldSets(t, "blocks/"+kind, fields, actual)
				}
			}
			compareEventFields(t, "events", want.events, got.events)
		})
	}
}

// TestClientToolsTextEditor: view, then str_replace with exact tabs and
// Unicode, one of two identical lines, and a new file. The first replacement
// is rejected, so every backend must see an error result and recover.
func TestClientToolsTextEditor(t *testing.T) {
	h := anthropic.New(t)
	messagesToolTargets(t, h, true, func(t *testing.T, tg target) *messagesLoop {
		loop := newMessagesLoop(hardtest.RepairFiles())
		loop.rejectEdits = 1
		answer := runMessagesLoop(t, h, tg, nil, clientToolRequest(hardtest.EditorPrompt, textEditorTool), loop)
		hardtest.RequireRepaired(t, tg.label, loop.workspace)
		t.Logf("[%s] calls %v, error results %d, max parallel %d, answer %q", tg.label, loop.calls, loop.failures, loop.parallel, answer)
		return loop
	})
}

// TestClientToolsBash: a failing command, then discovery with ls, cat and
// grep. Error results must reach the model on every backend.
func TestClientToolsBash(t *testing.T) {
	h := anthropic.New(t)
	messagesToolTargets(t, h, true, func(t *testing.T, tg target) *messagesLoop {
		loop := newMessagesLoop(hardtest.InvestigationFiles())
		answer := runMessagesLoop(t, h, tg, nil, clientToolRequest(hardtest.InvestigationPrompt, bashTool), loop)
		hardtest.RequireInvestigation(t, tg.label, answer)
		if loop.failures == 0 {
			t.Errorf("[%s] the model never ran the failing command; error replay not exercised", tg.label)
		}
		t.Logf("[%s] calls %v, error results %d, answer %q", tg.label, loop.calls, loop.failures, answer)
		return loop
	})
}

// TestClientToolsComputer: the computer toolset, one member call per action,
// screenshots as image tool results that name the toolset.
func TestClientToolsComputer(t *testing.T) {
	h := anthropic.New(t)
	messagesToolTargets(t, h, true, func(t *testing.T, tg target) *messagesLoop {
		loop := newMessagesLoop(nil)
		answer := runMessagesLoop(t, h, tg, nil, clientToolRequest(hardtest.ComputerPrompt, computerSet), loop)
		hardtest.RequireComputerOutcome(t, tg.label, loop.screen, answer)
		t.Logf("[%s] actions %v, clicks %v, answer %q", tg.label, loop.screen.Actions, loop.screen.Clicks, answer)
		return loop
	})
}

// TestClientToolsComputerSingleTool: the single computer tool with an action
// argument. The reference model only accepts the toolset, so only Wingman
// runs this version.
func TestClientToolsComputerSingleTool(t *testing.T) {
	h := anthropic.New(t)
	messagesToolTargets(t, h, false, func(t *testing.T, tg target) *messagesLoop {
		loop := newMessagesLoop(nil)
		answer := runMessagesLoop(t, h, tg, nil, clientToolRequest(hardtest.ComputerPrompt, computerTool), loop)
		hardtest.RequireComputerOutcome(t, tg.label, loop.screen, answer)
		t.Logf("[%s] actions %v, clicks %v, answer %q", tg.label, loop.screen.Actions, loop.screen.Clicks, answer)
		return loop
	})
}

// TestClientToolsRegexSearch: twenty deferred functions; the model writes
// regular expressions to discover the two it needs.
func TestClientToolsRegexSearch(t *testing.T) {
	h := anthropic.New(t)
	tools := []any{map[string]any{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"}}
	for _, tool := range hardtest.SearchCatalog() {
		tools = append(tools, map[string]any{
			"name": tool.Namespace + "_" + tool.Name, "description": tool.Description, "defer_loading": true,
			"input_schema": map[string]any{
				"type":       "object",
				"properties": map[string]any{tool.Param: map[string]any{"type": "string"}},
				"required":   []string{tool.Param},
			},
		})
	}
	messagesToolTargets(t, h, true, func(t *testing.T, tg target) *messagesLoop {
		loop := newMessagesLoop(nil)
		answer := runMessagesLoop(t, h, tg, nil, clientToolRequest(hardtest.SearchPrompt, tools...), loop)
		hardtest.RequireSearchAnswer(t, tg.label, answer)
		if loop.calls["crm_get_customer_tier"] == 0 || loop.calls["shipping_track_parcel"] == 0 {
			t.Errorf("[%s] expected calls to crm_get_customer_tier and shipping_track_parcel: %v", tg.label, loop.calls)
		}
		if len(blocksOfType(loop.content, "server_tool_use")) == 0 || len(blocksOfType(loop.content, "tool_search_tool_result")) == 0 {
			t.Errorf("[%s] no server tool search blocks in the content", tg.label)
		}
		t.Logf("[%s] calls %v, answer %q", tg.label, loop.calls, answer)
		return loop
	})
}

// TestClientToolsProviderRotation: the editor repair with bash available and
// adaptive thinking, on a different backend every round. Each backend
// replays tool calls, results and signed thinking from another backend.
func TestClientToolsProviderRotation(t *testing.T) {
	h := anthropic.New(t)
	h.Client.Timeout = 3 * time.Minute
	var models []string
	for _, model := range anthropic.DefaultModels() {
		h.RequireConfigured(t, model.Name)
		models = append(models, model.Name)
	}
	if len(models) < 2 {
		t.Skip("rotation needs at least two backends")
	}
	for offset := range models {
		order := append(append([]string{}, models[offset:]...), models[:offset]...)
		t.Run("from="+order[0], func(t *testing.T) {
			loop := newMessagesLoop(hardtest.RepairFiles())
			body := clientToolRequest(hardtest.RotationPrompt+hardtest.EditorPrompt, textEditorTool, bashTool)
			body["thinking"] = map[string]any{"type": "adaptive"}
			answer := runMessagesLoop(t, h, target{"wingman", h.Wingman, order[0]}, order, body, loop)
			hardtest.RequireRepaired(t, "wingman", loop.workspace)
			t.Logf("calls %v, error results %d, answer %q", loop.calls, loop.failures, answer)
		})
	}
}
