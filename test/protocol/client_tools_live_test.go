package protocol_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
)

func TestLiveEditorFunctions(t *testing.T) {
	liveClientFunctions(t, []string{"apply_patch", "str_replace_based_edit_tool"})
}

func TestLiveShellFunctions(t *testing.T) {
	liveClientFunctions(t, []string{"shell", "local_shell", "bash"})
}

// Compare each client action to the exact ordinary function the upstream
// returned. Replay synthetic receipts without editing files or running commands.
func liveClientFunctions(t *testing.T, names []string) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 90 * time.Second
	for _, name := range names {
		for _, source := range backends {
			t.Run(name+"/from="+source.name, func(t *testing.T) {
				wire, path, key, items, kind := "responses", "/v1/responses", "input", "output", name+"_call"
				body := map[string]any{"model": source.name}
				tool := map[string]any{"type": name}
				prompt := "Call " + name + " exactly once with the single command printf ORCHID."
				switch name {
				case "apply_patch":
					prompt = "Call apply_patch exactly once to create test.txt with one line ORCHID."
				case "local_shell":
					prompt = `Call local_shell exactly once with argv ["printf","ORCHID"].`
				case "bash":
					tool = map[string]any{"type": "bash_20250124", "name": name}
				case "str_replace_based_edit_tool":
					prompt = "Call str_replace_based_edit_tool exactly once using command insert with path /tmp/test.txt and insert_line 7 to insert ORCHID. Do not view the file."
					tool = map[string]any{"type": "text_editor_20250728", "name": name}
				}
				if name == "bash" || name == "str_replace_based_edit_tool" {
					wire, path, key, items, kind = "anthropic", "/v1/messages", "messages", "content", "tool_use"
					body["max_tokens"], body["output_config"] = 1024, map[string]any{"effort": "low"}
				} else {
					body["max_output_tokens"], body["reasoning"] = 1024, map[string]any{"effort": "low"}
				}
				user := map[string]any{"role": "user", "content": prompt + " After the tool result respond with only the receipt word, including on failure. Never retry."}
				body[key], body["tools"] = []any{user}, []any{tool}
				source.capture.reset()
				code, _, raw := post(t, local, path, body)
				requireStatus(t, code, 200, raw)
				native := source.capture.only(t)
				requireStatus(t, native.status, 200, native.body)
				declaration := at(object(t, native.requestBody), "tools", 0)
				equal(t, "ordinary function name", at(declaration, "name"), name)
				if at(declaration, "parameters") == nil && at(declaration, "input_schema") == nil {
					t.Fatal("missing Wingman schema")
				}
				call := singleToolItem(t, object(t, raw), items, kind)
				id, args := textValue(call["call_id"]), call["action"]
				if wire == "anthropic" {
					id, args = textValue(call["id"]), call["input"]
					equal(t, "tool name", call["name"], name)
				}
				switch name {
				case "str_replace_based_edit_tool":
					equal(t, "command", at(args, "command"), "insert")
					equal(t, "line", number(at(args, "insert_line")), 7)
				case "apply_patch":
					args = call["operation"]
					equal(t, "operation", at(args, "type"), "create_file")
					equal(t, "path", at(args, "path"), "test.txt")
				case "shell":
					equal(t, "environment", at(call, "environment", "type"), "local")
				case "local_shell":
					equal(t, "action", at(args, "type"), "exec")
				}
				upstream := readReference(t, source.protocol, strings.Contains(native.contentType, "text/event-stream"), native.body)
				reply := readReference(t, wire, false, raw)
				equal(t, "input usage", reply.input, upstream.input)
				equal(t, "output usage", reply.output, upstream.output)
				if len(upstream.calls) != 1 || id == "" || !strings.Contains(string(native.body), id) {
					t.Fatal("missing upstream call or changed ID")
				}
				got, _ := json.Marshal(args, json.Deterministic(true))
				equal(t, "upstream tool name", upstream.calls[0].Name, name)
				functionArgs := object(t, []byte(upstream.calls[0].Arguments))
				if name == "local_shell" {
					functionArgs["type"] = "exec"
					if _, ok := functionArgs["env"]; !ok {
						functionArgs["env"] = map[string]any{}
					}
				}
				want, _ := json.Marshal(functionArgs, json.Deterministic(true))
				equal(t, "function arguments", string(got), string(want))
				if !strings.Contains(string(got), "ORCHID") {
					t.Fatal("missing sentinel")
				}
				t.Logf("%s, input/output %d/%d", got, reply.input, reply.output)
				// Use one real source for each client format. Keep the call but
				// drop reasoning, exactly as a client switching providers may do.
				if wire != source.protocol {
					return
				}
				for _, dest := range backends {
					for _, failed := range []bool{false, true} {
						receipt, status := "SAPPHIRE", "completed"
						if failed {
							receipt, status = "AMBER", "failed"
							if name == "local_shell" {
								status = "incomplete"
							}
						}
						t.Run("to="+dest.name+"/"+status, func(t *testing.T) {
							if wire == "anthropic" {
								result := map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed, "content": "Receipt: " + receipt}
								body[key] = []any{user, map[string]any{"role": "assistant", "content": []any{call}}, map[string]any{"role": "user", "content": []any{result}}}
							} else if name == "shell" {
								outcome := map[string]any{"type": "exit", "exit_code": 0}
								if failed {
									outcome = map[string]any{"type": "timeout"}
								}
								output := []any{map[string]any{"stdout": "Receipt: " + receipt, "stderr": "", "outcome": outcome}}
								body[key] = []any{user, call, map[string]any{"type": "shell_call_output", "call_id": id, "output": output}}
							} else if name == "local_shell" {
								body[key] = []any{user, call, map[string]any{"type": "local_shell_call_output", "id": call["id"], "output": "Receipt: " + receipt, "status": status}}
							} else {
								body[key] = []any{user, call, map[string]any{"type": "apply_patch_call_output", "call_id": id, "status": status, "output": "Receipt: " + receipt}}
							}
							replay, out := asyncStream(t, local, wire, dest, body)
							checkAsyncAnswer(t, wire, replay, receipt)
							request := string(out.requestBody)
							if !strings.Contains(request, id) || !strings.Contains(request, "ORCHID") {
								t.Fatal("lost action during replay")
							}
							marked := strings.Contains(request, "Tool execution failed.") || strings.Contains(request, `"is_error":true`)
							equal(t, "failure reported to provider", marked, failed)
						})
					}
				}
			})
		}
	}
}

// A freeform operation can span several files and rename one of them.
// Ask the next provider for the destination, which is absent from the
// result and the replay prompt. No filesystem access is required.
func TestLiveEditorFreeform(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 90 * time.Second
	const patch = "*** Begin Patch\n*** Add File: alpha.txt\n+ORCHID\n*** Update File: beta.txt\n*** Move to: willow.txt\n*** End Patch\n"
	tool := map[string]any{"name": "apply_patch", "type": "custom", "description": "Pass a complete patch."}
	for i, b := range backends {
		destination := backends[(i+1)%len(backends)]
		t.Run(b.name+"/to="+destination.name, func(t *testing.T) {
			body := map[string]any{
				"model": b.name, "max_output_tokens": 1024, "tools": []any{tool},
				"input": "Call apply_patch exactly once with the following complete text, keeping both files and the move line.\n" + patch,
			}
			b.capture.reset()
			code, _, raw := post(t, local, "/v1/responses", body)
			requireStatus(t, code, 200, raw)
			native := b.capture.only(t)
			requireStatus(t, native.status, 200, native.body)
			upstream := readReference(t, b.protocol, strings.Contains(native.contentType, "text/event-stream"), native.body)
			if len(upstream.calls) != 1 {
				t.Fatalf("expected one ordinary function, got %v", upstream.calls)
			}
			call := singleToolItem(t, object(t, raw), "output", "custom_tool_call")
			equal(t, "name", call["name"], "apply_patch")
			equal(t, "raw input", call["input"], at(object(t, []byte(upstream.calls[0].Arguments)), "input"))
			equal(t, "all edits", strings.TrimSpace(textValue(call["input"])), strings.TrimSpace(patch))
			body["input"] = []any{
				map[string]any{"role": "user", "content": "Once the patch is applied, reply with only the destination filename of the move. No further tool calls."},
				call, map[string]any{"type": "custom_tool_call_output", "call_id": call["call_id"], "output": "Applied."},
			}
			result, replay := asyncStream(t, local, "responses", destination, body)
			checkAsyncAnswer(t, "responses", result, "WILLOW.TXT")
			if !strings.Contains(string(replay.requestBody), "ORCHID") || !strings.Contains(string(replay.requestBody), "*** Move to: willow.txt") {
				t.Fatal("lost file or rename on replay")
			}
		})
	}
}

// Only the test PNG and synthetic receipts are sent. No desktop is accessed.
func TestLiveComputerAndCustom(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 90 * time.Second
	for _, b := range backends {
		for _, scenario := range []string{"responses", "preview", "messages", "messages-20250124", "custom"} {
			t.Run(scenario+"/from="+b.name, func(t *testing.T) {
				wire, path, key, items, kind := "responses", "/v1/responses", "input", "output", "computer_call"
				name, prompt := "computer", "Call computer exactly once with only the screenshot action."
				tool := map[string]any{"type": "computer"}
				body := map[string]any{"model": b.name}
				if scenario == "custom" {
					name, kind, prompt = "receipt", "custom_tool_call", "Call receipt exactly once with the literal text ORCHID."
					tool = map[string]any{"type": "custom", "name": name, "format": map[string]any{"type": "grammar", "syntax": "regex", "definition": "ORCHID"}}
				}
				preview := scenario == "preview"
				if preview {
					tool = map[string]any{"type": "computer_use_preview", "display_width": 1280, "display_height": 800, "environment": "browser"}
				}
				if strings.HasPrefix(scenario, "messages") {
					wire, path, key, items, kind = "anthropic", "/v1/messages", "messages", "content", "tool_use"
					body["max_tokens"] = 1024
					version := "computer_20251124"
					if scenario == "messages-20250124" {
						version = "computer_20250124"
					}
					tool = map[string]any{"type": version, "name": name, "display_width_px": 1280, "display_height_px": 800}
				} else {
					body["max_output_tokens"] = 1024
				}
				user := map[string]any{"role": "user", "content": prompt + " After the result answer with only SAPPHIRE for success or AMBER for an error, even if the image is blank. Never retry."}
				body[key], body["tools"] = []any{user}, []any{tool}
				b.capture.reset()
				code, _, raw := post(t, local, path, body)
				requireStatus(t, code, 200, raw)
				up := b.capture.only(t)
				requireStatus(t, up.status, 200, up.body)
				schema := at(object(t, up.requestBody), "tools", 0)
				equal(t, "function name", at(schema, "name"), name)
				if at(schema, "input_schema") == nil && at(schema, "parameters") == nil {
					t.Fatal("missing function schema")
				}
				native := readReference(t, b.protocol, strings.Contains(up.contentType, "text/event-stream"), up.body)
				reply := readReference(t, wire, false, raw)
				equal(t, "input usage", reply.input, native.input)
				equal(t, "output usage", reply.output, native.output)
				if len(native.calls) != 1 {
					t.Fatalf("expected one function, got %v", native.calls)
				}
				call := singleToolItem(t, object(t, raw), items, kind)
				id := textValue(call["call_id"])
				args := object(t, []byte(native.calls[0].Arguments))
				switch scenario {
				case "messages", "messages-20250124":
					id = textValue(call["id"])
					equal(t, "action", at(call, "input", "action"), "screenshot")
					compareExactFields(t, "action input", call["input"], args)
				case "preview":
					equal(t, "action", at(call, "action", "type"), "screenshot")
					compareExactFields(t, "action", call["action"], at(args, "actions", 0))
				case "responses":
					equal(t, "first action", at(call, "actions", 0, "type"), "screenshot")
					compareExactFields(t, "action batch", call["actions"], args["actions"])
				case "custom":
					equal(t, "unwrapped input", call["input"], args["input"])
					equal(t, "input text", call["input"], "ORCHID")
				}
				if id == "" || !strings.Contains(string(up.body), id) {
					t.Fatal("call ID changed")
				}
				t.Logf("upstream %s, input/output %d/%d", native.calls[0].Arguments, reply.input, reply.output)
				for _, dest := range backends {
					for _, failed := range []bool{false, true} {
						word, status := "SAPPHIRE", "completed"
						if failed {
							word, status = "AMBER", "incomplete"
						}
						t.Run("to="+dest.name+"/"+status, func(t *testing.T) {
							switch scenario {
							case "custom":
								body[key] = []any{user, call, map[string]any{"type": "custom_tool_call_output", "call_id": id, "output": "Receipt processed.", "status": status}}
							case "responses", "preview":
								body[key] = []any{user, call, map[string]any{"type": "computer_call_output", "call_id": id, "status": status, "output": map[string]any{"type": "computer_screenshot", "image_url": "data:image/png;base64," + tinyPNG}}}
							case "messages", "messages-20250124":
								image := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": tinyPNG}}
								result := map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed, "content": []any{image}}
								if failed {
									result["content"] = "Screenshot failed."
								}
								body[key] = []any{user, map[string]any{"role": "assistant", "content": []any{call}}, map[string]any{"role": "user", "content": []any{result}}}
							}
							answer, sent := asyncStream(t, local, wire, dest, body)
							request := string(sent.requestBody)
							equal(t, "call and result ID count", strings.Count(request, id), 2)
							hasImage := scenario == "responses" || preview || wire == "anthropic" && !failed
							equal(t, "replayed screenshot", strings.Contains(request, tinyPNG), hasImage)
							marked := strings.Contains(request, "Tool execution failed.") || strings.Contains(request, `"is_error":true`)
							equal(t, "failure marker", marked, failed)
							checkAsyncAnswer(t, wire, answer, word)
						})
					}
				}
			})
		}
	}
}
