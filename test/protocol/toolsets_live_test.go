package protocol_test

import (
	"strings"
	"testing"
	"time"
)

// Only synthetic actions and receipts cross the network. Drop reasoning
// when switching models to exercise Gemini's function signature fallback.
func TestLiveToolsets(t *testing.T) {
	referenceLive(t)
	backends := asyncBackends()
	local := configuredGateway(t, configureReferenceBackends(t, backends))
	local.Client().Timeout = 90 * time.Second
	for _, kind := range []string{"computer", "browser", "gemini-browser", "gemini-desktop", "gemini-mobile"} {
		for _, src := range backends {
			t.Run(kind+"/from="+src.name, func(t *testing.T) {
				prompt := "Use only the " + kind + " toolset. Call its screenshot member exactly once."
				if strings.HasPrefix(kind, "gemini-") {
					prompt = "Call take_screenshot exactly once with an intent."
				}
				prompt += " When given a result, answer only SAPPHIRE for success, AMBER for error. Never retry. The sample image can be blank."
				user := map[string]any{"role": "user", "content": prompt}
				body := map[string]any{"model": src.name, "max_tokens": 1024, "tools": []any{map[string]any{"type": "computer_toolset_20260801"}, map[string]any{"type": "browser_toolset_20260801"}}, "messages": []any{user}}
				wire, path := "anthropic", "/v1/messages"
				if strings.HasPrefix(kind, "gemini-") {
					wire, path = "gemini", "/v1beta/models/"+src.name+":generateContent"
					user = map[string]any{"role": "user", "parts": []any{map[string]any{"text": prompt}}}
					body = map[string]any{"tools": []any{map[string]any{"computerUse": map[string]any{"environment": "ENVIRONMENT_" + strings.ToUpper(strings.TrimPrefix(kind, "gemini-"))}}}, "contents": []any{user}}
				}
				src.capture.reset()
				code, _, raw := post(t, local, path, body)
				requireStatus(t, code, 200, raw)
				up := src.capture.only(t)
				native := readReference(t, src.protocol, strings.Contains(up.contentType, "text/event-stream"), up.body)
				reply := readReference(t, wire, false, raw)
				equal(t, "input tokens", reply.input, native.input)
				equal(t, "output tokens", reply.output, native.output)
				equal(t, "native calls", len(native.calls), 1)
				var call map[string]any
				answer := object(t, raw)
				if strings.HasPrefix(kind, "gemini-") {
					for _, part := range at(answer, "candidates", 0, "content", "parts").([]any) {
						if c, ok := at(part, "functionCall").(map[string]any); ok {
							call = c
						}
					}
					equal(t, "action", call["name"], "take_screenshot")
					equal(t, "confirmation", at(call, "args", "safety_decision", "decision"), "require_confirmation")
					equal(t, "intent", at(call, "args", "intent"), at(object(t, []byte(native.calls[0].Arguments)), "intent"))
				} else {
					call = singleToolItem(t, answer, "content", "tool_use")
					equal(t, "toolset", call["toolset_name"], kind)
					equal(t, "member", call["name"], "screenshot")
					compareExactFields(t, "parameters", call["input"], object(t, []byte(native.calls[0].Arguments)))
				}
				id := textValue(call["id"])
				if id == "" || !strings.Contains(string(up.body), id) {
					t.Fatal("lost action ID")
				}
				for _, dst := range backends {
					for _, receipt := range []string{"SAPPHIRE", "AMBER"} {
						t.Run("to="+dst.name+"/"+receipt, func(t *testing.T) {
							failed := receipt == "AMBER"
							if strings.HasPrefix(kind, "gemini-") {
								fr := map[string]any{"name": call["name"], "id": id, "response": map[string]any{"status": "success", "safety_acknowledgement": true}, "parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": tinyPNG}}}}
								if failed {
									delete(fr, "parts")
									fr["response"] = map[string]any{"error": "Screenshot failed.", "safety_acknowledgement": true}
								}
								body["contents"] = []any{user, map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": call}}}, map[string]any{"role": "user", "parts": []any{map[string]any{"functionResponse": fr}}}}
								path = "/v1beta/models/" + dst.name + ":streamGenerateContent?alt=sse"
							} else {
								result := map[string]any{"type": "tool_result", "toolset_name": kind, "tool_use_id": id, "is_error": failed, "content": []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": tinyPNG}}}}
								if failed {
									result["content"] = "Screenshot failed."
								}
								body["model"], body["stream"] = dst.name, true
								body["messages"] = []any{user, map[string]any{"role": "assistant", "content": []any{call}}, map[string]any{"role": "user", "content": []any{result}}}
							}
							dst.capture.reset()
							code, _, raw := post(t, local, path, body)
							requireStatus(t, code, 200, raw)
							sent := dst.capture.only(t)
							equal(t, "call and result IDs", strings.Count(string(sent.requestBody), id), 2)
							equal(t, "image replayed", strings.Contains(string(sent.requestBody), tinyPNG), !failed)
							out := readReference(t, wire, true, raw)
							compareGeneration(t, "toolset", readReference(t, dst.protocol, strings.Contains(sent.contentType, "text/event-stream"), sent.body), out)
							equal(t, "receipt", strings.TrimSpace(out.text), receipt)
						})
					}
				}
			})
		}
	}
}
