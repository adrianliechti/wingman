package google

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/pkg/jsonutil"
	"github.com/adrianliechti/wingman/pkg/provider"

	"github.com/gorilla/websocket"
)

func TestGeminiSetupUsesJSONSchemaToolParameters(t *testing.T) {
	realtime, err := NewRealtime("", "gemini-3.1-flash-live-preview", WithToken("test"))
	if err != nil {
		t.Fatal(err)
	}
	options := realtime.Defaults()
	options.Tools = []provider.Tool{{
		Name: "complex_tool", Description: "Exercises the production tool schema surface.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"value": map[string]any{
					"anyOf": []any{
						map[string]any{"type": "string"},
						map[string]any{"type": "null"},
					},
				},
			},
			"required": []string{"value"},
		},
	}}

	message := geminiSetup("gemini-3.1-flash-live-preview", options)
	setup := message["setup"].(map[string]any)
	tools := setup["tools"].([]map[string]any)
	declarations := tools[0]["functionDeclarations"].([]map[string]any)
	declaration := declarations[0]
	if _, exists := declaration["parameters"]; exists {
		t.Fatal("Gemini setup used restricted parameters instead of parametersJsonSchema")
	}
	schema, ok := declaration["parametersJsonSchema"].(map[string]any)
	if !ok {
		t.Fatalf("parametersJsonSchema = %#v", declaration["parametersJsonSchema"])
	}
	if schema["additionalProperties"] != false {
		t.Errorf("JSON Schema keywords were not preserved: %#v", schema)
	}
}

func TestGeminiOpenAIVoiceAliases(t *testing.T) {
	tests := map[string]string{
		"alloy": "Kore",
		"marin": "Kore",
		"onyx":  "Puck",
		"Kore":  "Kore",
	}
	for input, want := range tests {
		if got := voiceForGemini(input); got != want {
			t.Errorf("voiceForGemini(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestGeminiLiveThinkingSetup(t *testing.T) {
	for _, tc := range []struct {
		model string
		level string
	}{
		{"gemini-3.8-live", ""},
		{"gemini-4-live", ""},
		{"gemini-3.8-live-extended-thinking", "LOW"},
		{"models/gemini-3.8-live-extended-thinking", "LOW"},
		{"MODELS/GEMINI-3.8-LIVE-EXTENDED-THINKING", "LOW"},
		{"gemini-3.8-live-extended-thinking-2026-09", "LOW"},
		{"gemini-3.1-flash-live-preview", ""},
	} {
		t.Run(tc.model, func(t *testing.T) {
			realtime, err := NewRealtime("", tc.model, WithToken("test"))
			if err != nil {
				t.Fatal(err)
			}
			setup := realtime.setup(realtime.Defaults())["setup"].(map[string]any)
			generation := setup["generationConfig"].(map[string]any)
			thinking, present := generation["thinkingConfig"]
			if tc.level != "" {
				config, ok := thinking.(map[string]any)
				if !ok || config["thinkingLevel"] != tc.level {
					t.Fatalf("thinkingConfig = %#v, want level %s", thinking, tc.level)
				}
			} else if present {
				t.Fatalf("unexpected thinkingConfig for %s: %#v", tc.model, thinking)
			}
		})
	}
}

func TestGeminiLiveTranslation(t *testing.T) {
	client, err := NewRealtime("", "gemini-4-live-translate", WithToken("test"))
	if err != nil {
		t.Fatal(err)
	}
	if !client.RealtimeCapabilities().TranslationOnly {
		t.Fatal("translation session must be marked as dedicated")
	}
	options := client.Defaults()
	options.Output.Language = "fr"
	options.Input.Transcription = &provider.RealtimeTranscription{}
	setup := client.setup(options)["setup"].(map[string]any)
	generation := setup["generationConfig"].(map[string]any)
	if config := generation["translationConfig"].(map[string]any); config["targetLanguageCode"] != "fr" {
		t.Fatalf("translationConfig = %v", config)
	}
	if generation["speechConfig"] != nil || setup["realtimeInputConfig"] != nil {
		t.Fatalf("unexpected voice or activity override: %v", setup)
	}
	var message geminiServerMessage
	if err := json.Unmarshal([]byte(`{"serverContent":{"turnComplete":true,"inputTranscription":{"text":"hello"},"outputTranscription":{"text":"bonjour"},"modelTurn":{"parts":[{"inlineData":{"data":"AAAAAA==","mimeType":"audio/pcm;rate=24000"}}]}}}`), &message); err != nil {
		t.Fatal(err)
	}
	session := &geminiRealtimeSession{translation: true}
	events := session.translate(message)
	if len(events) != 3 || events[0].Type != provider.RealtimeEventAudioDelta || len(events[0].Audio) != 4 || events[1].Role != provider.MessageRoleUser || events[1].Text != "hello" || events[2].Role != provider.MessageRoleAssistant || events[2].Text != "bonjour" {
		t.Fatalf("translated events = %+v", events)
	}
}

func TestGeminiThinkingWaitsForIdle(t *testing.T) {
	session := newGeminiTranslationTestSession()
	first := session.translate(decodeGeminiMessage(t, `{"serverContent":{"outputTranscription":{"text":"Let me check."}}}`))
	assertGeminiEventTypes(t, first, provider.RealtimeEventResponseStarted, provider.RealtimeEventContentStarted, provider.RealtimeEventTextDelta)
	responseID := first[0].ResponseID

	// generationComplete can precede the status-bearing turn boundary.
	assertGeminiEventTypes(t, session.translate(decodeGeminiMessage(t, `{"serverContent":{"generationComplete":true}}`)))
	// A completed spoken utterance does not finish background reasoning.
	progress := session.translate(decodeGeminiMessage(t, `{"serverContent":{"turnComplete":true,"interactionStatus":"IN_PROGRESS"}}`))
	assertGeminiEventTypes(t, progress)
	// Status is retained when a subsequent event omits it.
	assertGeminiEventTypes(t, session.translate(decodeGeminiMessage(t, `{"serverContent":{"turnComplete":true}}`)))

	answer := session.translate(decodeGeminiMessage(t, `{"serverContent":{"outputTranscription":{"text":"The answer is 42."}}}`))
	assertGeminiEventTypes(t, answer, provider.RealtimeEventTextDelta)
	if answer[0].ResponseID != responseID {
		t.Fatal("background reasoning started a second response")
	}
	if answer[0].ContentID != first[1].ContentID {
		t.Fatal("background reasoning split the spoken transcript")
	}
	// IDLE is authoritative even without another turnComplete flag.
	done := session.translate(decodeGeminiMessage(t, `{"serverContent":{"interactionStatus":"IDLE"}}`))
	assertGeminiEventTypes(t, done, provider.RealtimeEventContentDone, provider.RealtimeEventResponseDone)
	if done[1].ResponseID != responseID || done[1].StopReason != "completed" {
		t.Fatalf("completion = %#v", done[1])
	}
}

func TestGeminiThinkingAsyncToolHandoff(t *testing.T) {
	session := newGeminiTranslationTestSession()
	session.asyncTools = liveAsyncTools("gemini-3.8-live-extended-thinking")
	first := session.translate(decodeGeminiMessage(t, `{"serverContent":{"outputTranscription":{"text":"Checking."},"turnComplete":true,"interactionStatus":"IN_PROGRESS"}}`))
	assertGeminiEventTypes(t, first, provider.RealtimeEventResponseStarted, provider.RealtimeEventContentStarted, provider.RealtimeEventTextDelta)
	responseID := first[0].ResponseID
	called := session.translate(decodeGeminiMessage(t, `{"toolCall":{"functionCalls":[{"id":"call-1","name":"get_weather"}]}}`))
	assertGeminiEventTypes(t, called, provider.RealtimeEventContentDone, provider.RealtimeEventContentStarted, provider.RealtimeEventToolCall, provider.RealtimeEventContentDone)
	if called[2].ResponseID != responseID || !called[2].ToolCall.Async {
		t.Fatalf("tool handoff = %#v", called[2])
	}

	// Speech after the call belongs to the same response until IDLE.
	after := session.translate(decodeGeminiMessage(t, `{"serverContent":{"outputTranscription":{"text":"Still working."},"turnComplete":true}}`))
	assertGeminiEventTypes(t, after, provider.RealtimeEventContentStarted, provider.RealtimeEventTextDelta)
	done := session.translate(decodeGeminiMessage(t, `{"serverContent":{"interactionStatus":"IDLE"}}`))
	assertGeminiEventTypes(t, done, provider.RealtimeEventContentDone, provider.RealtimeEventResponseDone)
	if done[1].ResponseID != responseID {
		t.Fatal("tool call split the interaction")
	}
}

func TestGeminiThinkingInterruptionCompletesResponse(t *testing.T) {
	session := newGeminiTranslationTestSession()
	events := session.translate(decodeGeminiMessage(t, `{"serverContent":{"interactionStatus":"IN_PROGRESS","interrupted":true,"turnComplete":true}}`))
	assertGeminiEventTypes(t, events, provider.RealtimeEventResponseStarted, provider.RealtimeEventInterrupted, provider.RealtimeEventResponseDone)
	if events[2].StopReason != "interrupted" {
		t.Fatalf("stop reason = %q", events[2].StopReason)
	}
}

func TestGeminiUsageAfterToolHandoff(t *testing.T) {
	session := newGeminiTranslationTestSession()
	session.translate(decodeGeminiMessage(t, `{"toolCall":{"functionCalls":[{"id":"call-1","name":"get_weather"}]}}`))
	// Live sends this after toolCall, when the OpenAI tool turn is already
	// complete. It remains available for session accounting without opening
	// an otherwise empty response.
	usage := session.translate(decodeGeminiMessage(t, `{"usageMetadata":{"promptTokenCount":12,"responseTokenCount":3}}`))
	assertGeminiEventTypes(t, usage, provider.RealtimeEventUsage)
	if usage[0].ResponseID != "" || usage[0].Usage.InputTokens != 12 || usage[0].Usage.OutputTokens != 3 {
		t.Fatalf("session usage = %#v", usage[0])
	}
	answer := session.translate(decodeGeminiMessage(t, `{"serverContent":{"outputTranscription":{"text":"It is sunny."}}}`))
	assertGeminiEventTypes(t, answer, provider.RealtimeEventResponseStarted, provider.RealtimeEventContentStarted, provider.RealtimeEventTextDelta)
	done := session.translate(decodeGeminiMessage(t, `{"serverContent":{"turnComplete":true}}`))
	assertGeminiEventTypes(t, done, provider.RealtimeEventContentDone, provider.RealtimeEventResponseDone)
}

func TestGeminiSetupMapsTranscriptionAndVAD(t *testing.T) {
	realtime, err := NewRealtime("", "gemini-3.1-flash-live-preview", WithToken("test"))
	if err != nil {
		t.Fatal(err)
	}
	options := realtime.Defaults()
	options.Input.Transcription = &provider.RealtimeTranscription{Language: "de-CH"}
	options.Input.TurnDetection = &provider.RealtimeTurnDetection{
		Type: provider.RealtimeTurnDetectionSemantic, Eagerness: "high",
		PrefixPadding: 120 * time.Millisecond, SilenceDuration: 800 * time.Millisecond,
		CreateResponse: true, InterruptResponse: false,
	}

	setup := geminiSetup("gemini-3.1-flash-live-preview", options)["setup"].(map[string]any)
	transcription := setup["inputAudioTranscription"].(map[string]any)
	languages := transcription["languageCodes"].([]string)
	if len(languages) != 1 || languages[0] != "de-CH" {
		t.Fatalf("input transcription languages = %#v, want de-CH", languages)
	}
	input := setup["realtimeInputConfig"].(map[string]any)
	if got := input["activityHandling"]; got != "NO_INTERRUPTION" {
		t.Errorf("activityHandling = %v, want NO_INTERRUPTION", got)
	}
	detection := input["automaticActivityDetection"].(map[string]any)
	if detection["disabled"] != false || detection["prefixPaddingMs"] != int64(120) || detection["silenceDurationMs"] != int64(800) {
		t.Errorf("automaticActivityDetection = %#v", detection)
	}
	if got := detection["endOfSpeechSensitivity"]; got != "END_SENSITIVITY_HIGH" {
		t.Errorf("endOfSpeechSensitivity = %v", got)
	}

	options.Input.Transcription = &provider.RealtimeTranscription{Languages: []string{"de-CH", "en-US"}}
	several := geminiSetup("gemini-3.1-flash-live-preview", options)["setup"].(map[string]any)
	if languages := several["inputAudioTranscription"].(map[string]any)["languageCodes"].([]string); len(languages) != 2 || languages[1] != "en-US" {
		t.Fatalf("input transcription languages = %#v, want de-CH and en-US", languages)
	}

	// Unset keeps Gemini's automatic activity detection.
	unset := options
	unset.Input.TurnDetection = nil
	if config, ok := geminiSetup("gemini-3.1-flash-live-preview", unset)["setup"].(map[string]any)["realtimeInputConfig"]; ok {
		t.Errorf("unset realtimeInputConfig = %#v, want Gemini's defaults", config)
	}
	if merged := mergeGeminiRealtimeOptions(realtime.Defaults(), &unset); merged.Input.TurnDetection == nil || merged.Input.TurnDetection.Disabled() || !merged.Input.TurnDetection.CreateResponse {
		t.Errorf("merged turn detection = %#v, want automatic", merged.Input.TurnDetection)
	}

	options.Input.TurnDetection = &provider.RealtimeTurnDetection{Type: provider.RealtimeTurnDetectionNone}
	if err := validateGeminiRealtimeOptions(options); err != nil {
		t.Errorf("disabled turn detection: %v", err)
	}
	manual := geminiSetup("gemini-3.1-flash-live-preview", options)["setup"].(map[string]any)
	manualDetection := manual["realtimeInputConfig"].(map[string]any)["automaticActivityDetection"].(map[string]any)
	if manualDetection["disabled"] != true {
		t.Errorf("manual VAD setup = %#v", manualDetection)
	}
}

func TestGeminiRejectsTurnDetectionWithoutAutomaticResponse(t *testing.T) {
	realtime, err := NewRealtime("", "gemini-3.1-flash-live-preview", WithToken("test"))
	if err != nil {
		t.Fatal(err)
	}
	options := realtime.Defaults()
	options.Input.TurnDetection.CreateResponse = false
	if err := validateGeminiRealtimeOptions(options); err == nil || !strings.Contains(err.Error(), "response creation") {
		t.Fatalf("validate error = %v, want unsupported automatic response error", err)
	}
}

func TestGeminiRejectsRequiredToolChoice(t *testing.T) {
	realtime, err := NewRealtime("", "gemini-3.1-flash-live-preview", WithToken("test"))
	if err != nil {
		t.Fatal(err)
	}
	options := realtime.Defaults()
	options.ToolChoice = provider.ToolChoiceAny
	if err := validateGeminiRealtimeOptions(options); err == nil || !strings.Contains(err.Error(), "required tool choice") {
		t.Fatalf("validate error = %v, want unsupported required tool choice", err)
	}
}

func TestGeminiLiveTranscriptionDefaultsAndValidation(t *testing.T) {
	realtime, err := NewRealtime("", "gemini-3.5-transcribe-live", WithToken("test"))
	if err != nil {
		t.Fatal(err)
	}
	defaults := realtime.Defaults()
	if len(defaults.Output.Modalities) != 1 || defaults.Output.Modalities[0] != provider.RealtimeModalityText {
		t.Fatalf("transcription output modalities = %#v", defaults.Output.Modalities)
	}
	if defaults.Input.Transcription == nil || defaults.Output.Transcription {
		t.Fatalf("transcription defaults = %#v", defaults)
	}
	setup := geminiSetup("gemini-3.5-transcribe-live", defaults)["setup"].(map[string]any)
	if _, ok := setup["inputAudioTranscription"]; !ok {
		t.Fatal("transcription setup did not enable inputAudioTranscription")
	}
	generation := setup["generationConfig"].(map[string]any)
	modalities := generation["responseModalities"].([]string)
	if len(modalities) != 1 || modalities[0] != "TEXT" {
		t.Errorf("transcription setup modalities = %#v", modalities)
	}

	invalid := defaults
	invalid.Output.Modalities = []provider.RealtimeModality{provider.RealtimeModalityAudio}
	if err := validateGeminiRealtimeModelOptions("gemini-3.5-transcribe-live", invalid); err == nil {
		t.Fatal("dedicated transcription model accepted audio response modality")
	}
}

func TestGeminiAffectiveDialogIsOptInAndModelGated(t *testing.T) {
	if _, err := NewRealtime("", "gemini-3.1-flash-live-preview", WithToken("test"), WithAffectiveDialog(true)); err == nil {
		t.Fatal("Gemini 3.1 accepted unsupported affective dialog")
	}

	realtime, err := NewRealtime("", "gemini-2.5-flash-native-audio-preview-12-2025", WithToken("test"), WithAffectiveDialog(true))
	if err != nil {
		t.Fatal(err)
	}
	setup := realtime.setup(realtime.Defaults())["setup"].(map[string]any)
	if setup["enableAffectiveDialog"] != true {
		t.Errorf("enableAffectiveDialog = %v, want true", setup["enableAffectiveDialog"])
	}
	if !realtime.RealtimeCapabilities().Interruption {
		t.Error("Gemini 2.5 should support clientContent interruption")
	}

	threeOne, err := NewRealtime("", "gemini-3.1-flash-live-preview", WithToken("test"))
	if err != nil {
		t.Fatal(err)
	}
	threeOneSetup := threeOne.setup(threeOne.Defaults())["setup"].(map[string]any)
	if _, exists := threeOneSetup["enableAffectiveDialog"]; exists {
		t.Fatal("Gemini 3.1 setup unexpectedly enabled affective dialog")
	}
	capabilities := threeOne.RealtimeCapabilities()
	if capabilities.Interruption || !capabilities.InputActivityEvents {
		t.Errorf("Gemini 3.1 capabilities = %#v", capabilities)
	}
}

func TestGeminiTranscriptionActivityFinalizesBeforeModelTurn(t *testing.T) {
	session := newGeminiTranslationTestSession()

	started := session.translate(decodeGeminiMessage(t, `{"voiceActivity":{"voiceActivityType":"ACTIVITY_START"}}`))
	assertGeminiEventTypes(t, started, provider.RealtimeEventInputSpeechStarted)
	itemID := started[0].ItemID
	if itemID == "" {
		t.Fatal("activity start has no item ID")
	}

	preview := session.translate(decodeGeminiMessage(t, `{"serverContent":{"interimInputTranscription":{"text":"Hal"}}}`))
	assertGeminiEventTypes(t, preview, provider.RealtimeEventInputTranscriptionPreview)
	if preview[0].Text != "Hal" || preview[0].Stage != provider.RealtimeGenerationSpeculative {
		t.Errorf("preview = %#v", preview[0])
	}

	finalWhileSpeaking := session.translate(decodeGeminiMessage(t, `{"serverContent":{"inputTranscription":{"text":"Hallo."}}}`))
	if len(finalWhileSpeaking) != 0 {
		t.Fatalf("final transcript emitted before activity end: %#v", finalWhileSpeaking)
	}

	ended := session.translate(decodeGeminiMessage(t, `{"voiceActivity":{"voiceActivityType":"ACTIVITY_END"}}`))
	assertGeminiEventTypes(t, ended,
		provider.RealtimeEventInputSpeechStopped,
		provider.RealtimeEventInputCommitted,
		provider.RealtimeEventContentStarted,
		provider.RealtimeEventTextDelta,
		provider.RealtimeEventContentDone,
	)
	for _, event := range ended {
		if event.ItemID != itemID {
			t.Errorf("%s item ID = %q, want %q", event.Type, event.ItemID, itemID)
		}
	}
	if ended[3].Text != "Hallo." {
		t.Errorf("final transcript = %q", ended[3].Text)
	}

	// inputTranscription is authoritative and independently ordered. Without a
	// voiceActivity envelope it must complete immediately, not wait for the
	// assistant's turnComplete event.
	standalone := newGeminiTranslationTestSession().translate(decodeGeminiMessage(t, `{"serverContent":{"inputTranscription":{"text":"Hello."}}}`))
	assertGeminiEventTypes(t, standalone,
		provider.RealtimeEventContentStarted,
		provider.RealtimeEventTextDelta,
		provider.RealtimeEventContentDone,
	)
}

func TestGeminiInterruptionWithoutPriorOutputStillCompletesResponse(t *testing.T) {
	session := newGeminiTranslationTestSession()
	interrupted := session.translate(decodeGeminiMessage(t, `{"serverContent":{"interrupted":true}}`))
	assertGeminiEventTypes(t, interrupted,
		provider.RealtimeEventResponseStarted,
		provider.RealtimeEventInterrupted,
	)
	if interrupted[1].ResponseID == "" {
		t.Fatal("interruption has no response ID")
	}

	done := session.translate(decodeGeminiMessage(t, `{"serverContent":{"turnComplete":true}}`))
	assertGeminiEventTypes(t, done, provider.RealtimeEventResponseDone)
	if done[0].StopReason != "interrupted" {
		t.Errorf("stop reason = %q", done[0].StopReason)
	}
}

func TestGeminiToolCancellationRejectsLateResults(t *testing.T) {
	session := newGeminiTranslationTestSession()
	called := session.translate(decodeGeminiMessage(t, `{"toolCall":{"functionCalls":[{"id":"call-1","name":"get_weather"}]}}`))
	assertGeminiEventTypes(t, called,
		provider.RealtimeEventResponseStarted,
		provider.RealtimeEventContentStarted,
		provider.RealtimeEventToolCall,
		provider.RealtimeEventContentDone,
		provider.RealtimeEventResponseDone,
	)
	if got := called[2].ToolCall.Arguments; got != "{}" {
		t.Errorf("nil tool arguments = %q, want {}", got)
	}

	cancelled := session.translate(decodeGeminiMessage(t, `{"toolCallCancellation":{"ids":["call-1"]}}`))
	if len(cancelled) != 0 {
		t.Fatalf("tool cancellation manufactured events: %#v", cancelled)
	}
	if err := session.SendToolResult(context.Background(), "call-1", `{}`); err == nil || !strings.Contains(err.Error(), "unknown tool call") {
		t.Fatalf("late tool result error = %v", err)
	}
}

func TestGeminiManualActivityFramesOnlyAudio(t *testing.T) {
	session, messages, closeCapture := newGeminiWireCapture(t)
	defer closeCapture()
	session.options.Input.TurnDetection = &provider.RealtimeTurnDetection{Type: provider.RealtimeTurnDetectionNone}

	if err := session.SendAudio(context.Background(), []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	if err := session.CommitAudio(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertGeminiRealtimeInputKeys(t, messages, "activityStart", "audio", "activityEnd")

	if err := session.SendMessage(context.Background(), provider.UserMessage("hello")); err != nil {
		t.Fatal(err)
	}
	// A text turn must not create an empty audio activity. Use the next audio
	// turn as a wire barrier to catch stray activityEnd frames as well.
	if err := session.SendAudio(context.Background(), []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	if err := session.SendMessage(context.Background(), provider.UserMessage("while speaking")); err != nil {
		t.Fatal(err)
	}
	if err := session.CommitAudio(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertGeminiRealtimeInputKeys(t, messages, "text", "activityStart", "audio", "text", "activityEnd")
}

func newGeminiTranslationTestSession() *geminiRealtimeSession {
	return &geminiRealtimeSession{toolNames: make(map[string]string)}
}

func decodeGeminiMessage(t *testing.T, raw string) geminiServerMessage {
	t.Helper()
	var message geminiServerMessage
	if err := json.Unmarshal([]byte(raw), &message); err != nil {
		t.Fatal(err)
	}
	return message
}

func assertGeminiEventTypes(t *testing.T, events []provider.RealtimeEvent, want ...provider.RealtimeEventType) {
	t.Helper()
	if len(events) != len(want) {
		t.Fatalf("event count = %d, want %d: %#v", len(events), len(want), events)
	}
	for i, eventType := range want {
		if events[i].Type != eventType {
			t.Fatalf("event[%d] = %q, want %q: %#v", i, events[i].Type, eventType, events)
		}
	}
}

func newGeminiWireCapture(t *testing.T) (*geminiRealtimeSession, <-chan map[string]any, func()) {
	t.Helper()
	messages := make(chan map[string]any, 16)
	readErrors := make(chan error, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(w, request, nil)
		if err != nil {
			readErrors <- err
			return
		}
		defer conn.Close()
		for {
			var message map[string]any
			_, data, err := conn.ReadMessage()
			if err == nil {
				err = jsonutil.Unmarshal(data, &message)
			}
			if err != nil {
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					readErrors <- err
				}
				return
			}
			messages <- message
		}
	}))

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	session := &geminiRealtimeSession{
		ctx: ctx, cancel: cancel, conn: conn, events: make(chan provider.RealtimeEvent, 16),
		options: provider.RealtimeOptions{
			Input: provider.RealtimeInputOptions{
				Audio: provider.RealtimeAudioFormat{Encoding: provider.RealtimeAudioPCM, SampleRate: 16000, SampleSize: 16, Channels: 1},
			},
		},
		toolNames: make(map[string]string),
	}
	cleanup := func() {
		_ = session.Close()
		server.Close()
		select {
		case err := <-readErrors:
			if err != nil && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "use of closed network connection") {
				t.Errorf("capture websocket: %v", err)
			}
		default:
		}
	}
	return session, messages, cleanup
}

func assertGeminiRealtimeInputKeys(t *testing.T, messages <-chan map[string]any, want ...string) {
	t.Helper()
	for i, key := range want {
		select {
		case message := <-messages:
			realtimeInput, ok := message["realtimeInput"].(map[string]any)
			if !ok {
				t.Fatalf("message[%d] has no realtimeInput: %#v", i, message)
			}
			if _, ok := realtimeInput[key]; !ok {
				t.Fatalf("message[%d] = %#v, want key %q", i, realtimeInput, key)
			}
			if key == "audio" {
				audio := realtimeInput[key].(map[string]any)
				if audio["data"] != base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4}) || audio["mimeType"] != "audio/pcm;rate=16000" {
					t.Errorf("audio message = %#v", audio)
				}
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for Gemini message[%d] key %q", i, key)
		}
	}
}

func TestGeminiLiveToolNumbers(t *testing.T) {
	const args = `{"id":9007199254740993,"values":[1.234567890123456789,1e400,null,false]}`
	session := newGeminiTranslationTestSession()
	events := session.translate(decodeGeminiMessage(t, `{"toolCall":{"functionCalls":[{"id":"call-1","name":"lookup","args":`+args+`}]}}`))
	found := false
	for _, event := range events {
		if event.ToolCall != nil {
			found = true
			if event.ToolCall.Arguments != args {
				t.Fatalf("tool arguments changed: %s", event.ToolCall.Arguments)
			}
		}
	}
	if !found {
		t.Fatal("missing tool call")
	}

	wire, messages, closeCapture := newGeminiWireCapture(t)
	defer closeCapture()
	wire.toolNames["call-1"] = "lookup"
	if err := wire.SendToolResult(t.Context(), "call-1", args); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-messages:
		responses := message["toolResponse"].(map[string]any)["functionResponses"].([]any)
		result := responses[0].(map[string]any)["response"].(map[string]any)["result"]
		data, err := json.Marshal(result, json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != args {
			t.Fatalf("tool result changed: %s", data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing tool response")
	}
}

func TestGeminiLiveToolBehavior(t *testing.T) {
	for _, tt := range []struct {
		model string
		async *bool
		want  string
	}{
		{"gemini-4-live", nil, ""},
		{"gemini-4-live", new(true), "NON_BLOCKING"},
		{"models/gemini-3.8-live", new(false), "BLOCKING"},
		{"gemini-2.5-flash-native-audio-preview", new(true), "NON_BLOCKING"},
		{"gemini-3.8-live-extended-thinking-preview", new(true), ""},
		{"gemini-3.8-live-extended-thinking-preview", new(false), "reject"},
		{"gemini-3.1-flash-live-preview", new(true), "reject"},
		{"gemini-3.1-flash-live-preview", new(false), ""},
		{"gemini-4-live-translate", new(true), "reject"},
	} {
		options := provider.RealtimeOptions{Tools: []provider.Tool{{Name: "lookup", Async: tt.async}}}
		err := validateGeminiRealtimeModelOptions(tt.model, options)
		if tt.want == "reject" {
			if err == nil {
				t.Errorf("%s accepted an unsupported tool behavior", tt.model)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tt.model, err)
		}
		setup := geminiSetup(tt.model, options)["setup"].(map[string]any)
		tools := setup["tools"].([]map[string]any)
		fn := tools[0]["functionDeclarations"].([]map[string]any)[0]
		if got, _ := fn["behavior"].(string); got != tt.want {
			t.Errorf("%s: behavior %q, want %q", tt.model, got, tt.want)
		}
	}
}

func TestGeminiLiveAsyncToolContinuesTurn(t *testing.T) {
	s, frames, closeCapture := newGeminiWireCapture(t)
	defer closeCapture()
	s.options.Tools = []provider.Tool{{Name: "lookup", Async: new(true)}, {Name: "status"}}
	s.asyncTools = liveAsyncTools("gemini-4-live")
	events := s.translate(decodeGeminiMessage(t, `{"toolCall":{"functionCalls":[{"id":"a","name":"status"},{"id":"b","name":"lookup"}]}}`))
	assertGeminiEventTypes(t, events, provider.RealtimeEventResponseStarted,
		provider.RealtimeEventContentStarted, provider.RealtimeEventToolCall, provider.RealtimeEventContentDone,
		provider.RealtimeEventContentStarted, provider.RealtimeEventToolCall, provider.RealtimeEventContentDone)
	if !events[2].ToolCall.Async || !events[5].ToolCall.Async {
		t.Fatal("non-blocking calls lost async flag")
	}
	done := s.translate(decodeGeminiMessage(t, `{"serverContent":{"modelTurn":{"parts":[{"text":"Still here."}]},"turnComplete":true}}`))
	assertGeminiEventTypes(t, done, provider.RealtimeEventContentStarted, provider.RealtimeEventTextDelta, provider.RealtimeEventContentDone, provider.RealtimeEventResponseDone)
	if done[3].ResponseID != events[0].ResponseID {
		t.Fatal("non-blocking calls split one response")
	}
	s.translate(decodeGeminiMessage(t, `{"toolCallCancellation":{"ids":["a"]}}`))
	if err := s.SendToolResult(t.Context(), "a", "stale"); err == nil {
		t.Fatal("accepted result after cancellation")
	}
	if err := s.SendToolResult(t.Context(), "b", "ok"); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-frames:
		result := frame["toolResponse"].(map[string]any)["functionResponses"].([]any)[0].(map[string]any)
		if result["id"] != "b" || result["name"] != "lookup" || result["scheduling"] != nil || result["willContinue"] != nil {
			t.Fatalf("bad late result: %v", frame)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no tool result sent")
	}
	if err := s.SendToolResult(t.Context(), "b", "duplicate"); err == nil {
		t.Fatal("accepted duplicate result")
	}
}
