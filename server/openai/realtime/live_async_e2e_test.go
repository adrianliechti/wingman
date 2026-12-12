package realtime_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/pkg/provider/google"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/gorilla/websocket"
)

// WINGMAN_ASYNC_REALTIME_LIVE=1 go test ./server/openai/realtime -run TestLiveAsyncRealtime -count=1 -v
// One paid session per model. Text input and spoken output avoid a separate TTS dependency.
func TestLiveAsyncRealtime(t *testing.T) {
	if os.Getenv("WINGMAN_ASYNC_REALTIME_LIVE") != "1" {
		t.Skip("set WINGMAN_ASYNC_REALTIME_LIVE=1 for paid realtime async tool checks")
	}
	loadDotenv(t)
	t.Run("openai", func(t *testing.T) {
		target, closeAdapter := startOpenAIAdapter(t, liveSettings{
			apiKey:        requiredEnv(t, "OPENAI_API_KEY"),
			baseURL:       envOr("OPENAI_BASE_URL", "https://api.openai.com/v1"),
			realtimeModel: envOr("OPENAI_REALTIME_MODEL", "gpt-realtime-2.1"),
		})
		defer closeAdapter()
		exerciseAsyncTool(t, target, "openai")
	})
	t.Run("gemini", func(t *testing.T) {
		model := envOr("GEMINI_REALTIME_MODEL", "gemini-4-live")
		upstream, err := google.NewRealtime("", model, google.WithToken(requiredEnv(t, "GEMINI_API_KEY")))
		if err != nil {
			t.Fatal(err)
		}
		target, closeAdapter := startRealtimeAdapter(t, model, upstream)
		defer closeAdapter()
		exerciseAsyncTool(t, target, "gemini")
	})
	t.Run("nova", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
			t.Skip("no AWS SigV4 credentials available for Nova Sonic")
		}
		target, closeAdapter := startNovaAdapter(t)
		defer closeAdapter()
		exerciseAsyncTool(t, target, "nova")
	})
}

func exerciseAsyncTool(t *testing.T, target liveTarget, backend string) {
	t.Helper()
	name := target.name
	conn, _, err := websocket.DefaultDialer.Dial(target.url, target.headers)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	readLiveUntil(t, name, conn, 10*time.Second, func(events []map[string]any) bool {
		return hasLiveEvent(events, "session.created")
	})
	// OpenAI and Nova have no native switch. Keep standard Realtime clients
	// free of extra fields. Gemini's configurable tools exercise the extension.
	explicitAsync := backend == "gemini"
	tool := weatherTool()
	if explicitAsync {
		tool["async"] = true
	}
	writeLive(t, name, conn, map[string]any{"type": "session.update", "session": map[string]any{
		"type": "realtime", "output_modalities": []string{"audio"}, "tools": []any{tool},
		"instructions": "Answer in short English phrases. Call get_weather only once for weather. " +
			"While it runs, answer unrelated requests immediately. When it returns, say the verification word from the result.",
	}})
	readLiveUntil(t, name, conn, 10*time.Second, func(events []map[string]any) bool {
		return hasLiveEvent(events, "session.updated")
	})

	read := readLiveUntil
	if backend == "nova" {
		streamLiveSilence(t, name, conn, 500*time.Millisecond)
		read = readNovaUntil
	}
	say := func(text string) {
		t.Helper()
		writeLive(t, name, conn, map[string]any{"type": "conversation.item.create", "item": map[string]any{
			"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": text}},
		}})
		writeLive(t, name, conn, map[string]any{"type": "response.create"})
	}
	turn := func(phase string) []map[string]any {
		t.Helper()
		events := read(t, name+" "+phase, conn, 30*time.Second, func(events []map[string]any) bool {
			return hasLiveEvent(events, "response.done")
		})
		validateLiveTrace(t, name, events)
		t.Logf("%s %s: %q", name, phase, outputTranscript(events))
		return events
	}
	say("Call get_weather now for New York. Tell me the verification word when you have the result.")
	call := turn("tool request")
	assertWeatherToolCall(t, name, call)
	assertToolPartialOrder(t, name, call)
	id := toolCallID(t, name, call)
	for _, event := range call {
		if liveToolDone(event) {
			item := event["item"].(map[string]any)
			async, present := item["async"]
			if item["call_id"] != id || present != explicitAsync || (present && async != true) {
				t.Fatalf("%s inconsistent function call item: %v", name, item)
			}
		}
	}

	say("While that is pending, repeat just the word BLUE.")
	pending := turn("while pending")
	if !strings.Contains(strings.ToUpper(outputTranscript(pending)), "BLUE") {
		t.Fatal("missing independent answer while the tool was pending")
	}
	writeLive(t, name, conn, map[string]any{"type": "conversation.item.create", "item": map[string]any{
		"type": "function_call_output", "call_id": id,
		"output": `{"city":"New York","condition":"sunny","verification_word":"ORCHID"}`,
	}})
	writeLive(t, name, conn, map[string]any{"type": "response.create", "response": map[string]any{"tool_choice": "none"}})
	final := turn("late result")
	if !strings.Contains(strings.ToUpper(outputTranscript(final)), "ORCHID") {
		t.Fatal("missing verification word supplied only in the late result")
	}
	for _, events := range [][]map[string]any{pending, final} {
		if !hasLiveEvent(events, "response.output_audio.delta") || hasLiveEvent(events, "response.function_call_arguments.done") {
			t.Errorf("%s expected speech without a repeated tool call", name)
		}
	}
}
