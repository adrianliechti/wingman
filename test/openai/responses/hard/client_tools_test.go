package hard_test

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/test/hardtest"
	"github.com/adrianliechti/wingman/test/harness"
	"github.com/adrianliechti/wingman/test/openai"
)

// Client tool scenarios run complete agent loops with apply_patch, the
// freeform patch tool, shell, local_shell, computer, custom tools and hosted
// tool search. The client executes every call against the simulated
// workspace, shell and screen in hardtest, so a translation defect shows up
// as a wrong file or answer. Each loop runs on the reference and on Wingman
// with every backend, where these tools travel as ordinary functions; the
// rotation scenario switches backends on every round.

// codexPatchGrammar is the Lark grammar Codex declares for apply_patch.
const codexPatchGrammar = `start: begin_patch hunk+ end_patch
begin_patch: "*** Begin Patch" LF
end_patch: "*** End Patch" LF?

hunk: add_hunk | delete_hunk | update_hunk
add_hunk: "*** Add File: " filename LF add_line+
delete_hunk: "*** Delete File: " filename LF
update_hunk: "*** Update File: " filename LF change_move? change?

filename: /(.+)/
add_line: "+" /(.*)/ LF -> line

change_move: "*** Move to: " filename LF
change: (change_context | change_line)+ eof_line?
change_context: ("@@" | "@@ " /(.+)/) LF
change_line: ("+" | "-" | " ") /(.*)/ LF
eof_line: "*** End of File" LF

%import common.LF
`

var (
	shellTool     = map[string]any{"type": "shell"}
	applyPatch    = map[string]any{"type": "apply_patch"}
	freeformPatch = map[string]any{
		"type":        "custom",
		"name":        "apply_patch",
		"description": "Use the `apply_patch` tool to edit files. This is a FREEFORM tool, so do not wrap the patch in JSON.",
		"format":      map[string]any{"type": "grammar", "syntax": "lark", "definition": codexPatchGrammar},
	}
)

// clientLoop answers client calls and records what the loop did.
type clientLoop struct {
	workspace *hardtest.Workspace
	screen    *hardtest.Screen
	custom    func(name, input string) string

	// rejectPatches fails that many apply_patch calls without applying them.
	rejectPatches int

	calls    map[string]int
	statuses map[string]map[string]bool
	failures int
	parallel int
	output   []any
	events   []*harness.SSEEvent
}

func newClientLoop(files map[string]string) *clientLoop {
	return &clientLoop{workspace: hardtest.NewWorkspace(files), screen: hardtest.NewScreen(), calls: map[string]int{}, statuses: map[string]map[string]bool{}}
}

func clientToolBody(prompt string, tools ...any) map[string]any {
	return map[string]any{
		"store":             false,
		"max_output_tokens": 8192,
		"reasoning":         map[string]any{"effort": "low"},
		"include":           []string{"reasoning.encrypted_content"},
		"tools":             tools,
		"input":             userInput(prompt),
	}
}

// runClientLoop answers every client call and replays the whole output,
// reasoning included, until the model answers with text. Rounds alternate
// between JSON and SSE, so every loop exercises both encoders and replays
// items produced by either. With several models the backend changes every
// round.
func runClientLoop(t *testing.T, h *openai.Harness, tg target, models []string, body map[string]any, loop *clientLoop) string {
	t.Helper()

	input := append([]any{}, body["input"].([]any)...)
	for round := range 12 {
		request := maps.Clone(body)
		request["input"] = input
		current := tg
		if len(models) > 0 {
			current.model = models[round%len(models)]
		}
		stream := round%2 == 1
		r := runFlowRound(t, h, current, request, stream)
		output := r.output()
		if r.response["status"] != "completed" {
			t.Fatalf("[%s] round %d on %s (stream=%t): status %v, details %v", tg.label, round+1, current.model, stream, r.response["status"], r.response["incomplete_details"])
		}
		loop.output = append(loop.output, output...)
		loop.events = append(loop.events, r.events...)

		results := loop.answer(t, tg.label, output)
		t.Logf("[%s] round %d on %s (stream=%t): %s", tg.label, round+1, current.model, stream, summarizeItems(output))
		input = append(input, output...)
		if len(results) == 0 {
			return messageText(r.response)
		}
		input = append(input, results...)
	}

	t.Fatalf("[%s] client tool loop did not finish within 12 rounds", tg.label)
	return ""
}

func summarizeItems(output []any) string {
	var parts []string
	for _, raw := range output {
		item, _ := raw.(map[string]any)
		kind, _ := item["type"].(string)
		switch kind {
		case "shell_call", "local_shell_call":
			action, _ := json.Marshal(item["action"])
			kind += string(action)
		case "apply_patch_call":
			op, _ := item["operation"].(map[string]any)
			kind += fmt.Sprintf("(%v %v)", op["type"], op["path"])
		case "custom_tool_call":
			kind += fmt.Sprintf("(%v %q)", item["name"], item["input"])
		case "computer_call":
			actions, _ := json.Marshal(item["actions"])
			kind += string(actions)
		case "function_call":
			kind += fmt.Sprintf("(%v.%v %v)", item["namespace"], item["name"], item["arguments"])
		case "message":
			kind += fmt.Sprintf("(%q)", messageText(map[string]any{"output": []any{item}}))
		}
		parts = append(parts, kind)
	}
	return strings.Join(parts, ", ")
}

func (l *clientLoop) answer(t *testing.T, label string, output []any) []any {
	t.Helper()

	var results []any
	for _, raw := range output {
		item, _ := raw.(map[string]any)
		kind, _ := item["type"].(string)
		callID, _ := item["call_id"].(string)
		switch kind {
		case "reasoning", "message", "tool_search_call", "tool_search_output":
			continue
		}
		if callID == "" {
			t.Fatalf("[%s] %s without call_id: %v", label, kind, item)
		}
		if l.statuses[kind] == nil {
			l.statuses[kind] = map[string]bool{}
		}
		status, _ := item["status"].(string)
		l.statuses[kind][status] = true
		l.calls[kind]++

		switch kind {
		case "shell_call":
			action, _ := item["action"].(map[string]any)
			commands, _ := action["commands"].([]any)
			if len(commands) == 0 {
				t.Fatalf("[%s] shell_call without commands: %v", label, item)
			}
			var chunks []any
			for _, raw := range commands {
				command, _ := raw.(string)
				result := l.workspace.Run(command)
				if result.ExitCode != 0 {
					l.failures++
				}
				chunks = append(chunks, map[string]any{
					"stdout": result.Stdout, "stderr": result.Stderr,
					"outcome": map[string]any{"type": "exit", "exit_code": result.ExitCode},
				})
			}
			output := map[string]any{"type": "shell_call_output", "call_id": callID, "output": chunks}
			if limit := action["max_output_length"]; limit != nil {
				output["max_output_length"] = limit
			}
			results = append(results, output)

		case "local_shell_call":
			action, _ := item["action"].(map[string]any)
			if action["type"] != "exec" {
				t.Errorf("[%s] local_shell_call action type %v, want exec", label, action["type"])
			}
			var argv []string
			for _, arg := range action["command"].([]any) {
				s, _ := arg.(string)
				argv = append(argv, s)
			}
			env := map[string]string{}
			for key, value := range asObject(action["env"]) {
				env[key], _ = value.(string)
			}
			workdir, _ := action["working_directory"].(string)
			result := l.workspace.Exec(argv, workdir, env)
			if result.ExitCode != 0 {
				l.failures++
			}
			text := result.Output()
			if result.ExitCode != 0 {
				text += fmt.Sprintf("\n(exit code %d)", result.ExitCode)
			}
			// local_shell_call_output answers the call item's id.
			results = append(results, map[string]any{"type": "local_shell_call_output", "id": item["id"], "output": text, "status": "completed"})

		case "apply_patch_call":
			operation, _ := item["operation"].(map[string]any)
			var summary string
			var err error
			if l.rejectPatches > 0 {
				l.rejectPatches--
				err = fmt.Errorf("%v changed on disk after it was read; read it again and retry", operation["path"])
			} else {
				summary, err = l.workspace.ApplyOperation(operation)
			}
			status := "completed"
			if err != nil {
				status, summary = "failed", "Error: "+err.Error()
				l.failures++
			}
			results = append(results, map[string]any{"type": "apply_patch_call_output", "call_id": callID, "status": status, "output": summary})

		case "custom_tool_call":
			name, _ := item["name"].(string)
			input, ok := item["input"].(string)
			if !ok {
				t.Fatalf("[%s] custom_tool_call input is not text: %v", label, item)
			}
			results = append(results, map[string]any{"type": "custom_tool_call_output", "call_id": callID, "output": l.custom(name, input)})

		case "computer_call":
			actions, _ := item["actions"].([]any)
			if len(actions) == 0 {
				t.Fatalf("[%s] computer_call without actions: %v", label, item)
			}
			for _, raw := range actions {
				if err := l.screen.Act(asObject(raw)); err != nil {
					t.Errorf("[%s] invalid computer action: %v", label, err)
				}
			}
			result := map[string]any{"type": "computer_call_output", "call_id": callID, "output": map[string]any{"type": "computer_screenshot", "image_url": l.screen.DataURL()}}
			if checks, _ := item["pending_safety_checks"].([]any); len(checks) > 0 {
				result["acknowledged_safety_checks"] = checks
			}
			results = append(results, result)

		case "function_call":
			name, _ := item["name"].(string)
			arguments, _ := item["arguments"].(string)
			text, _ := hardtest.SearchResult(name, arguments)
			l.calls[fmt.Sprintf("%v.%s", item["namespace"], name)]++
			results = append(results, map[string]any{"type": "function_call_output", "call_id": callID, "output": text})

		default:
			t.Fatalf("[%s] unexpected output item %s: %v", label, kind, item)
		}
	}
	l.parallel = max(l.parallel, len(results))
	return results
}

func asObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

// clientToolTargets runs a scenario once on the reference and then on
// Wingman with every configured backend. Wingman's item and event fields are
// compared with the reference loop's.
func clientToolTargets(t *testing.T, h *openai.Harness, reference bool, run func(t *testing.T, tg target) *clientLoop) {
	h.Client.Timeout = 3 * time.Minute

	var want *clientLoop
	if reference {
		t.Run("openai", func(t *testing.T) {
			want = run(t, target{"openai", h.OpenAI, h.ReferenceModel})
		})
	}
	for _, model := range openai.DefaultModels() {
		t.Run(model.Name, func(t *testing.T) {
			h.RequireConfigured(t, model.Name)
			got := run(t, target{"wingman", h.Wingman, model.Name})
			if want == nil || got == nil {
				return
			}
			compareItemFields(t, "items", want.output, got.output)
			compareEventFields(t, "events", want.events, got.events)
			for kind, statuses := range got.statuses {
				if expected, ok := want.statuses[kind]; ok && !maps.Equal(expected, statuses) {
					t.Errorf("%s status %v, reference %v", kind, keys(statuses), keys(expected))
				}
			}
		})
	}
}

// TestClientToolsApplyPatch: read with shell, edit with typed apply_patch
// operations. The V4A diffs must carry tabs, Unicode and enough context to
// change only one of two identical lines. The first patch is rejected, so
// every backend must see a failed output and retry.
func TestClientToolsApplyPatch(t *testing.T) {
	h := openai.New(t)
	clientToolTargets(t, h, true, func(t *testing.T, tg target) *clientLoop {
		loop := newClientLoop(hardtest.RepairFiles())
		loop.rejectPatches = 1
		answer := runClientLoop(t, h, tg, nil, clientToolBody(hardtest.PatchPrompt, shellTool, applyPatch), loop)
		hardtest.RequireRepaired(t, tg.label, loop.workspace)
		if loop.calls["apply_patch_call"] < 3 {
			t.Errorf("[%s] expected a retry after the rejected patch and the create, got %v", tg.label, loop.calls)
		}
		t.Logf("[%s] calls %v, failed results %d, max parallel %d, answer %q", tg.label, loop.calls, loop.failures, loop.parallel, answer)
		return loop
	})
}

// TestClientToolsFreeformPatch: Codex's freeform apply_patch with its Lark
// grammar. One raw patch adds, updates, deletes and moves files.
func TestClientToolsFreeformPatch(t *testing.T) {
	h := openai.New(t)
	clientToolTargets(t, h, true, func(t *testing.T, tg target) *clientLoop {
		loop := newClientLoop(hardtest.RepairFiles())
		patches := 0
		loop.custom = func(name, input string) string {
			if name != "apply_patch" {
				t.Errorf("[%s] unexpected custom tool %q", tg.label, name)
				return "Error: unknown tool"
			}
			patches++
			if strings.HasPrefix(strings.TrimSpace(input), "{") {
				t.Errorf("[%s] freeform patch arrived wrapped in JSON: %q", tg.label, input)
			}
			summary, err := loop.workspace.ApplyEnvelope(input)
			if err != nil {
				loop.failures++
				return "Error: " + err.Error()
			}
			return summary
		}
		answer := runClientLoop(t, h, tg, nil, clientToolBody(hardtest.FreeformPrompt, shellTool, freeformPatch), loop)
		hardtest.RequireFreeformRepaired(t, tg.label, loop.workspace)
		if patches != 1 {
			t.Logf("[%s] the model used %d patches instead of one", tg.label, patches)
		}
		t.Logf("[%s] calls %v, failed results %d, answer %q", tg.label, loop.calls, loop.failures, answer)
		return loop
	})
}

// TestClientToolsShell: a failing command, then discovery with ls, cat and
// grep. Exit codes and stderr must reach the model on every backend.
func TestClientToolsShell(t *testing.T) {
	h := openai.New(t)
	clientToolTargets(t, h, true, func(t *testing.T, tg target) *clientLoop {
		loop := newClientLoop(hardtest.InvestigationFiles())
		answer := runClientLoop(t, h, tg, nil, clientToolBody(hardtest.InvestigationPrompt, shellTool), loop)
		hardtest.RequireInvestigation(t, tg.label, answer)
		if loop.failures == 0 {
			t.Errorf("[%s] the model never ran the failing command; failure replay not exercised", tg.label)
		}
		t.Logf("[%s] calls %v, failed commands %d, answer %q", tg.label, loop.calls, loop.failures, answer)
		return loop
	})
}

// TestClientToolsLocalShell: the same task with an argv tool. Its outputs
// answer the call item's id rather than the call_id. The reference model no
// longer accepts local_shell, so only Wingman runs it.
func TestClientToolsLocalShell(t *testing.T) {
	h := openai.New(t)
	clientToolTargets(t, h, false, func(t *testing.T, tg target) *clientLoop {
		loop := newClientLoop(hardtest.InvestigationFiles())
		answer := runClientLoop(t, h, tg, nil, clientToolBody(hardtest.InvestigationPrompt, map[string]any{"type": "local_shell"}), loop)
		hardtest.RequireInvestigation(t, tg.label, answer)
		if loop.calls["local_shell_call"] == 0 {
			t.Errorf("[%s] no local_shell_call: %v", tg.label, loop.calls)
		}
		t.Logf("[%s] calls %v, failed commands %d, answer %q", tg.label, loop.calls, loop.failures, answer)
		return loop
	})
}

// TestClientToolsComputer: screenshots go back as images, the click must hit
// the green square, and only a later screenshot reveals the result.
func TestClientToolsComputer(t *testing.T) {
	h := openai.New(t)
	clientToolTargets(t, h, true, func(t *testing.T, tg target) *clientLoop {
		loop := newClientLoop(nil)
		body := clientToolBody(hardtest.ComputerPrompt, map[string]any{"type": "computer"})
		answer := runClientLoop(t, h, tg, nil, body, loop)
		hardtest.RequireComputerOutcome(t, tg.label, loop.screen, answer)
		t.Logf("[%s] actions %v, clicks %v, answer %q", tg.label, loop.screen.Actions, loop.screen.Clicks, answer)
		return loop
	})
}

// TestClientToolsCustom: a regex-constrained custom tool and a freeform tool
// whose input is itself JSON text. The first note fails, so the model must
// retry after an error output.
func TestClientToolsCustom(t *testing.T) {
	h := openai.New(t)
	tools := []any{
		map[string]any{
			"type": "custom", "name": "order_lookup",
			"description": "Look up an order by its order number.",
			"format":      map[string]any{"type": "grammar", "syntax": "regex", "definition": `ORD-[0-9]{6}`},
		},
		map[string]any{
			"type": "custom", "name": "send_note",
			"description": "Send a note to the customer. The input is the raw note text.",
		},
	}
	clientToolTargets(t, h, true, func(t *testing.T, tg target) *clientLoop {
		loop := newClientLoop(nil)
		var lookups, notes []string
		loop.custom = func(name, input string) string {
			switch name {
			case "order_lookup":
				lookups = append(lookups, input)
				if strings.TrimSpace(input) != "ORD-482913" {
					return "Error: order numbers look like ORD-482913."
				}
				return hardtest.OrderLookupResult
			case "send_note":
				notes = append(notes, input)
				if len(notes) == 1 {
					return "Error: the notification service is temporarily unavailable (HTTP 503). Retry the same call once."
				}
				return "Note delivered."
			}
			t.Errorf("[%s] unexpected custom tool %q", tg.label, name)
			return "Error: unknown tool"
		}
		answer := runClientLoop(t, h, tg, nil, clientToolBody(hardtest.CustomPrompt, tools...), loop)
		if len(lookups) == 0 || lookups[0] != "ORD-482913" {
			t.Errorf("[%s] order_lookup inputs %q, want ORD-482913 first", tg.label, lookups)
		}
		if len(notes) < 2 {
			t.Errorf("[%s] send_note was not retried after the error: %q", tg.label, notes)
		} else {
			hardtest.RequireNote(t, tg.label, notes[len(notes)-1])
		}
		if !strings.Contains(strings.ToUpper(answer), "SENT") {
			t.Errorf("[%s] answer %q, want SENT", tg.label, answer)
		}
		t.Logf("[%s] lookups %q, notes %q, answer %q", tg.label, lookups, notes, answer)
		return loop
	})
}

// TestClientToolsHostedSearch: twenty deferred functions in six namespaces.
// Two discoveries are needed before the two calls that answer the question.
func TestClientToolsHostedSearch(t *testing.T) {
	h := openai.New(t)
	namespaces := map[string][]any{}
	var order []string
	for _, tool := range hardtest.SearchCatalog() {
		if _, ok := namespaces[tool.Namespace]; !ok {
			order = append(order, tool.Namespace)
		}
		namespaces[tool.Namespace] = append(namespaces[tool.Namespace], map[string]any{
			"type": "function", "name": tool.Name, "description": tool.Description, "defer_loading": true,
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{tool.Param: map[string]any{"type": "string"}},
				"required":   []string{tool.Param},
			},
		})
	}
	tools := []any{map[string]any{"type": "tool_search"}}
	for _, name := range order {
		tools = append(tools, map[string]any{"type": "namespace", "name": name, "description": "Tools for " + name + ".", "tools": namespaces[name]})
	}
	clientToolTargets(t, h, true, func(t *testing.T, tg target) *clientLoop {
		loop := newClientLoop(nil)
		answer := runClientLoop(t, h, tg, nil, clientToolBody(hardtest.SearchPrompt, tools...), loop)
		hardtest.RequireSearchAnswer(t, tg.label, answer)
		if loop.calls["crm.get_customer_tier"] == 0 || loop.calls["shipping.track_parcel"] == 0 {
			t.Errorf("[%s] expected namespaced calls to crm.get_customer_tier and shipping.track_parcel: %v", tg.label, loop.calls)
		}
		if len(itemsOfType(loop.output, "tool_search_call")) == 0 || len(itemsOfType(loop.output, "tool_search_output")) == 0 {
			t.Errorf("[%s] no hosted search items in the output", tg.label)
		}
		t.Logf("[%s] calls %v, answer %q", tg.label, loop.calls, answer)
		return loop
	})
}

// TestClientToolsProviderRotation: the patch repair with a different backend
// on every round. Each backend replays calls, results and reasoning that
// another backend produced.
func TestClientToolsProviderRotation(t *testing.T) {
	h := openai.New(t)
	h.Client.Timeout = 3 * time.Minute
	var models []string
	for _, model := range openai.DefaultModels() {
		h.RequireConfigured(t, model.Name)
		models = append(models, model.Name)
	}
	if len(models) < 2 {
		t.Skip("rotation needs at least two backends")
	}
	for offset := range models {
		order := append(append([]string{}, models[offset:]...), models[:offset]...)
		t.Run("from="+order[0], func(t *testing.T) {
			loop := newClientLoop(hardtest.RepairFiles())
			body := clientToolBody(hardtest.RotationPrompt+hardtest.PatchPrompt, shellTool, applyPatch)
			answer := runClientLoop(t, h, target{"wingman", h.Wingman, order[0]}, order, body, loop)
			hardtest.RequireRepaired(t, "wingman", loop.workspace)
			t.Logf("calls %v, failed results %d, answer %q", loop.calls, loop.failures, answer)
		})
	}
}
