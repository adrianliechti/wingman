package google

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adrianliechti/wingman/pkg/provider"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const defaultGeminiLiveURL = "https://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

// Gemini keeps sending audio frames after audioStreamEnd, even in silence.
// Use the fixed drain window from Google's Live Translation WebSocket example.
const geminiTranslationDrain = 5 * time.Second

var _ provider.Realtime = (*Realtime)(nil)

type geminiRealtimeDialer func(context.Context, string, http.Header) (*websocket.Conn, *http.Response, error)

// Realtime implements Gemini Live using its raw BidiGenerateContent WebSocket
// protocol. It intentionally does not expose Gemini message shapes above this
// package.
type Realtime struct {
	*Config

	url  string
	dial geminiRealtimeDialer
}

func NewRealtime(rawURL, model string, options ...Option) (*Realtime, error) {
	cfg := &Config{model: model, client: provider.DefaultClient}
	for _, option := range options {
		option(cfg)
	}
	if cfg.affectiveDialog && !matchesModel(model, AffectiveDialogModels) {
		return nil, fmt.Errorf("gemini live: affective dialog is not supported by model %q", model)
	}
	if cfg.token == "" {
		cfg.token = os.Getenv("GEMINI_API_KEY")
		if cfg.token == "" {
			cfg.token = os.Getenv("GOOGLE_API_KEY")
		}
	}
	if rawURL == "" {
		rawURL = defaultGeminiLiveURL
	}

	dialer := geminiWebSocketDialer(cfg.client)
	return &Realtime{
		Config: cfg,
		url:    rawURL,
		dial: func(ctx context.Context, target string, headers http.Header) (*websocket.Conn, *http.Response, error) {
			return dialer.DialContext(ctx, target, headers)
		},
	}, nil
}

func (r *Realtime) Defaults() provider.RealtimeOptions {
	defaults := provider.RealtimeOptions{
		ToolChoice: provider.ToolChoiceAuto,
		Input: provider.RealtimeInputOptions{
			Audio: provider.RealtimeAudioFormat{
				Encoding: provider.RealtimeAudioPCM, SampleRate: 16000, SampleSize: 16, Channels: 1,
			},
			TurnDetection: &provider.RealtimeTurnDetection{
				Type:           provider.RealtimeTurnDetectionServer,
				CreateResponse: true, InterruptResponse: true,
			},
		},
		Output: provider.RealtimeOutputOptions{
			Modalities: []provider.RealtimeModality{provider.RealtimeModalityAudio},
			Audio: provider.RealtimeAudioFormat{
				Encoding: provider.RealtimeAudioPCM, SampleRate: 24000, SampleSize: 16, Channels: 1,
			},
			Voice:         "Kore",
			Transcription: true,
		},
	}
	if matchesModel(r.model, LiveTranscriptionModels) {
		defaults.Input.Transcription = &provider.RealtimeTranscription{}
		defaults.Output.Modalities = []provider.RealtimeModality{provider.RealtimeModalityText}
		defaults.Output.Transcription = false
	}
	if matchesModel(r.model, liveTranslationModels) {
		defaults.Input.TurnDetection = nil
		defaults.Output.Language = "es"
		defaults.Output.Voice = ""
	}
	return defaults
}

func (r *Realtime) RealtimeCapabilities() provider.RealtimeCapabilities {
	translation := matchesModel(r.model, liveTranslationModels)
	return provider.RealtimeCapabilities{
		AsyncTools:        liveAsyncTools(r.model),
		TranscriptionOnly: matchesModel(r.model, LiveTranscriptionModels),
		TranslationOnly:   translation,
		// Gemini reports automatic and manually-signaled activity using native
		// voiceActivity messages.
		InputActivityEvents: !translation,
		Interruption:        matchesModel(r.model, ClientContentInterruptModels),
	}
}

func liveAsyncTools(model string) provider.AsyncToolSupport {
	switch {
	case matchesModel(model, liveTranslationModels), matchesModel(model, LiveTranscriptionModels):
		return provider.NoAsyncTools
	case matchesModel(model, LiveThinkingModels):
		return provider.AsyncOnly
	case matchesModel(model, []string{"gemini-4-live", "gemini-3.8-live"}):
		return provider.AsyncByDefault
	case matchesModel(model, []string{"gemini-2.5-flash-native-audio", "gemini-2.5-flash-live", "gemini-live-2.5-flash"}):
		return provider.AsyncByDeclaration
	default:
		return provider.NoAsyncTools
	}
}

func (r *Realtime) Connect(ctx context.Context, options *provider.RealtimeOptions) (provider.RealtimeSession, error) {
	resolved := mergeGeminiRealtimeOptions(r.Defaults(), options)
	if err := validateGeminiRealtimeOptions(resolved); err != nil {
		return nil, err
	}
	if err := validateGeminiRealtimeModelOptions(r.model, resolved); err != nil {
		return nil, err
	}

	target, err := r.websocketURL()
	if err != nil {
		return nil, err
	}
	conn, response, err := r.dial(ctx, target, nil)
	if err != nil {
		if response != nil {
			if response.Body != nil {
				_ = response.Body.Close()
			}
			return nil, fmt.Errorf("gemini live: websocket handshake returned %s: %w", response.Status, err)
		}
		return nil, fmt.Errorf("gemini live: %w", err)
	}
	conn.SetReadLimit(32 << 20)

	sessionCtx, cancel := context.WithCancel(ctx)
	session := &geminiRealtimeSession{
		ctx:                    sessionCtx,
		cancel:                 cancel,
		conn:                   conn,
		events:                 make(chan provider.RealtimeEvent, 128),
		ready:                  make(chan error, 1),
		options:                resolved,
		asyncTools:             liveAsyncTools(r.model),
		toolNames:              make(map[string]string),
		translation:            matchesModel(r.model, liveTranslationModels),
		clientContentInterrupt: matchesModel(r.model, ClientContentInterruptModels),
	}
	go session.receive()

	if err := session.send(ctx, r.setup(resolved)); err != nil {
		_ = session.Close()
		return nil, err
	}

	select {
	case err := <-session.ready:
		if err != nil {
			_ = session.Close()
			return nil, err
		}
	case <-ctx.Done():
		_ = session.Close()
		return nil, ctx.Err()
	case <-time.After(15 * time.Second):
		_ = session.Close()
		return nil, errors.New("gemini live: timed out waiting for setupComplete")
	}

	if len(resolved.History) > 0 {
		turns := make([]map[string]any, 0, len(resolved.History))
		for _, message := range resolved.History {
			if message.Text() == "" || message.Role == provider.MessageRoleSystem {
				continue
			}
			role := "user"
			if message.Role == provider.MessageRoleAssistant {
				role = "model"
			}
			turns = append(turns, map[string]any{"role": role, "parts": []map[string]any{{"text": message.Text()}}})
		}
		if len(turns) > 0 {
			if err := session.send(ctx, map[string]any{"clientContent": map[string]any{"turns": turns, "turnComplete": true}}); err != nil {
				_ = session.Close()
				return nil, err
			}
		}
	}

	return session, nil
}

func (r *Realtime) setup(options provider.RealtimeOptions) map[string]any {
	message := geminiSetup(r.model, options)
	if r.affectiveDialog {
		message["setup"].(map[string]any)["enableAffectiveDialog"] = true
	}
	return message
}

func (r *Realtime) websocketURL() (string, error) {
	u, err := url.Parse(r.url)
	if err != nil {
		return "", fmt.Errorf("gemini live: invalid URL: %w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("gemini live: unsupported URL scheme %q", u.Scheme)
	}
	query := u.Query()
	if r.token != "" {
		query.Set("key", r.token)
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func geminiWebSocketDialer(client *http.Client) *websocket.Dialer {
	dialer := *websocket.DefaultDialer
	if client == nil {
		return &dialer
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport == nil {
		return &dialer
	}
	dialer.Proxy = transport.Proxy
	dialer.NetDialContext = transport.DialContext
	dialer.HandshakeTimeout = transport.TLSHandshakeTimeout
	if transport.TLSClientConfig != nil {
		dialer.TLSClientConfig = transport.TLSClientConfig.Clone()
	} else {
		dialer.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return &dialer
}

func mergeGeminiRealtimeOptions(defaults provider.RealtimeOptions, options *provider.RealtimeOptions) provider.RealtimeOptions {
	if options == nil {
		return defaults
	}
	result := *options
	result.Tools = slices.Clone(options.Tools)
	result.History = slices.Clone(options.History)
	result.Output.Modalities = slices.Clone(options.Output.Modalities)
	// Unset turn detection is Gemini's automatic activity detection.
	if turn := cmp.Or(options.Input.TurnDetection, defaults.Input.TurnDetection); turn != nil {
		clone := *turn
		result.Input.TurnDetection = &clone
	}
	if options.Input.Transcription != nil {
		transcription := *options.Input.Transcription
		result.Input.Transcription = &transcription
	}
	if result.Output.Voice == "" {
		result.Output.Voice = defaults.Output.Voice
	}
	if result.Output.Language == "" {
		result.Output.Language = defaults.Output.Language
	}
	if result.Input.Audio.Encoding == "" {
		result.Input.Audio = defaults.Input.Audio
	}
	if result.Output.Audio.Encoding == "" {
		result.Output.Audio = defaults.Output.Audio
	}
	if result.ToolChoice == "" {
		result.ToolChoice = defaults.ToolChoice
	}
	if len(result.Output.Modalities) == 0 {
		result.Output.Modalities = slices.Clone(defaults.Output.Modalities)
	}
	return result
}

func validateGeminiRealtimeOptions(options provider.RealtimeOptions) error {
	if options.Input.Audio.Encoding != provider.RealtimeAudioPCM || options.Input.Audio.SampleSize != 16 || options.Input.Audio.Channels != 1 || options.Input.Audio.SampleRate <= 0 {
		return errors.New("gemini live: input audio must be mono 16-bit PCM with a declared sample rate")
	}
	if options.Output.Audio.Encoding != provider.RealtimeAudioPCM || options.Output.Audio.SampleSize != 16 || options.Output.Audio.Channels != 1 || options.Output.Audio.SampleRate != 24000 {
		return errors.New("gemini live: output audio must be mono 16-bit PCM at 24000 Hz")
	}
	if len(options.Output.Modalities) != 1 {
		return errors.New("gemini live: exactly one output modality is required")
	}
	if turn := options.Input.TurnDetection; turn != nil && !turn.Disabled() && !turn.CreateResponse {
		return errors.New("gemini live: automatic activity detection cannot disable automatic response creation")
	}
	if options.ToolChoice == provider.ToolChoiceAny {
		return errors.New("gemini live: required tool choice is not supported by the Live API")
	}
	return nil
}

func validateGeminiRealtimeModelOptions(model string, options provider.RealtimeOptions) error {
	if err := liveAsyncTools(model).Validate(options.Tools, options.History); err != nil {
		return err
	}
	if matchesModel(model, liveTranslationModels) {
		if len(options.Output.Modalities) != 1 || options.Output.Modalities[0] != provider.RealtimeModalityAudio {
			return errors.New("gemini live translation: response modality must be audio")
		}
		if strings.TrimSpace(options.Output.Language) == "" {
			return errors.New("gemini live translation: target language is required")
		}
		if len(options.Tools) > 0 || len(options.History) > 0 {
			return errors.New("gemini live translation: tools and history are unsupported")
		}
	}
	if !matchesModel(model, LiveTranscriptionModels) {
		return nil
	}
	if len(options.Output.Modalities) != 1 || options.Output.Modalities[0] != provider.RealtimeModalityText {
		return errors.New("gemini live transcription: response modality must be text")
	}
	if options.Input.Transcription == nil {
		return errors.New("gemini live transcription: input audio transcription must be enabled")
	}
	if len(options.Tools) > 0 {
		return errors.New("gemini live transcription: tools are not supported by the dedicated transcription model")
	}
	return nil
}

func geminiSetup(model string, options provider.RealtimeOptions) map[string]any {
	modalities := make([]string, len(options.Output.Modalities))
	for i, modality := range options.Output.Modalities {
		modalities[i] = strings.ToUpper(string(modality))
	}
	generation := map[string]any{"responseModalities": modalities}
	if matchesModel(model, LiveThinkingModels) {
		// Extended Thinking requires an explicit level; standard 3.8 Live
		// rejects thinkingConfig. LOW keeps the default voice latency modest.
		generation["thinkingConfig"] = map[string]any{"thinkingLevel": "LOW"}
	}
	if options.MaxTokens != nil {
		generation["maxOutputTokens"] = *options.MaxTokens
	}
	if slices.Contains(options.Output.Modalities, provider.RealtimeModalityAudio) && options.Output.Voice != "" {
		generation["speechConfig"] = map[string]any{
			"voiceConfig": map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": voiceForGemini(options.Output.Voice)}},
		}
	}

	setup := map[string]any{
		"model":            "models/" + strings.TrimPrefix(model, "models/"),
		"generationConfig": generation,
	}
	if options.Instructions != "" {
		setup["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": options.Instructions}}}
	}
	if len(options.Tools) > 0 && options.ToolChoice != provider.ToolChoiceNone {
		functions := make([]map[string]any, 0, len(options.Tools))
		asyncTools := liveAsyncTools(model)
		for _, tool := range options.Tools {
			if tool.Name == "" {
				continue
			}
			// parameters is Gemini's restricted protobuf Schema and rejects
			// otherwise-valid JSON Schema keywords used by Wingman tools. The
			// Value-typed parametersJsonSchema field preserves those schemas.
			fn := map[string]any{
				"name": tool.Name, "description": tool.Description,
				"parametersJsonSchema": tool.Parameters,
			}
			if tool.Async != nil && asyncTools.Configurable() {
				fn["behavior"] = "BLOCKING"
				if *tool.Async {
					fn["behavior"] = "NON_BLOCKING"
				}
			}
			functions = append(functions, fn)
		}
		setup["tools"] = []map[string]any{{"functionDeclarations": functions}}
	}
	if matchesModel(model, liveTranslationModels) {
		generation["translationConfig"] = map[string]any{"targetLanguageCode": strings.TrimSpace(options.Output.Language)}
	} else if config := geminiRealtimeInputConfig(options.Input.TurnDetection); config != nil {
		setup["realtimeInputConfig"] = config
	}
	if options.Input.Transcription != nil {
		transcription := map[string]any{}
		languages := options.Input.Transcription.Languages
		if language := strings.TrimSpace(options.Input.Transcription.Language); language != "" {
			languages = []string{language}
		}
		if len(languages) > 0 {
			transcription["languageCodes"] = languages
		}
		setup["inputAudioTranscription"] = transcription
	}
	if options.Output.Transcription || slices.Contains(options.Output.Modalities, provider.RealtimeModalityAudio) {
		setup["outputAudioTranscription"] = map[string]any{}
	}
	if len(options.History) > 0 {
		setup["historyConfig"] = map[string]any{"initialHistoryInClientContent": true}
	}
	return map[string]any{"setup": setup}
}

func geminiRealtimeInputConfig(turn *provider.RealtimeTurnDetection) map[string]any {
	if turn == nil {
		return nil // Gemini's defaults
	}
	if turn.Disabled() {
		return map[string]any{"automaticActivityDetection": map[string]any{"disabled": true}}
	}

	detection := map[string]any{"disabled": false}
	if turn.PrefixPadding > 0 {
		detection["prefixPaddingMs"] = turn.PrefixPadding.Milliseconds()
	}
	if turn.SilenceDuration > 0 {
		detection["silenceDurationMs"] = turn.SilenceDuration.Milliseconds()
	}
	switch strings.ToLower(turn.Eagerness) {
	case "high":
		detection["endOfSpeechSensitivity"] = "END_SENSITIVITY_HIGH"
	case "low":
		detection["endOfSpeechSensitivity"] = "END_SENSITIVITY_LOW"
	}

	activityHandling := "START_OF_ACTIVITY_INTERRUPTS"
	if !turn.InterruptResponse {
		activityHandling = "NO_INTERRUPTION"
	}
	return map[string]any{
		"automaticActivityDetection": detection,
		"activityHandling":           activityHandling,
	}
}

func voiceForGemini(voice string) string {
	trimmed := strings.TrimSpace(voice)
	switch strings.ToLower(trimmed) {
	case "alloy", "coral", "marin", "nova", "sage", "shimmer":
		return "Kore"
	case "ash", "ballad", "echo", "fable", "onyx", "verse":
		return "Puck"
	case "":
		return "Kore"
	default:
		return trimmed
	}
}

type geminiRealtimeSession struct {
	ctx                    context.Context
	cancel                 context.CancelFunc
	conn                   *websocket.Conn
	events                 chan provider.RealtimeEvent
	ready                  chan error
	options                provider.RealtimeOptions
	asyncTools             provider.AsyncToolSupport
	clientContentInterrupt bool
	translation            bool
	translationEnding      atomic.Bool
	translationAudioBytes  int64

	sendMu    sync.Mutex
	stateMu   sync.Mutex
	closeOnce sync.Once
	closed    atomic.Bool
	toolNames map[string]string

	manualActivity bool

	responseID         string
	assistantItemID    string
	assistantContentID string
	assistantType      provider.RealtimeContentType
	assistantOpen      bool
	inputItemID        string
	inputContentID     string
	inputOpen          bool
	inputActivity      bool
	pendingInputText   string
	interrupted        bool
	interactionStatus  string
}

var _ provider.RealtimeSession = (*geminiRealtimeSession)(nil)

func (s *geminiRealtimeSession) Update(context.Context, *provider.RealtimeOptions) error {
	return provider.UnsupportedRealtimeOperation("session update")
}

func (s *geminiRealtimeSession) SendAudio(ctx context.Context, audio []byte) error {
	if len(audio) == 0 {
		return nil
	}
	if s.translationEnding.Load() {
		return errors.New("gemini live translation: audio stream has ended")
	}
	if !s.translation && s.options.Input.TurnDetection.Disabled() {
		if err := s.beginManualActivity(ctx); err != nil {
			return err
		}
	}
	return s.send(ctx, map[string]any{"realtimeInput": map[string]any{"audio": map[string]any{
		"data":     base64.StdEncoding.EncodeToString(audio),
		"mimeType": fmt.Sprintf("audio/pcm;rate=%d", s.options.Input.Audio.SampleRate),
	}}})
}

func (s *geminiRealtimeSession) CommitAudio(ctx context.Context) error {
	if s.translation {
		if !s.translationEnding.CompareAndSwap(false, true) {
			return nil
		}
		if err := s.send(ctx, map[string]any{"realtimeInput": map[string]any{"audioStreamEnd": true}}); err != nil {
			s.translationEnding.Store(false)
			return err
		}
		return s.conn.NetConn().SetReadDeadline(time.Now().Add(geminiTranslationDrain))
	}
	if s.options.Input.TurnDetection.Disabled() {
		return s.endManualActivity(ctx)
	}
	return s.send(ctx, map[string]any{"realtimeInput": map[string]any{"audioStreamEnd": true}})
}

func (s *geminiRealtimeSession) ClearAudio(context.Context) error {
	return provider.UnsupportedRealtimeOperation("audio buffer clearing")
}

func (s *geminiRealtimeSession) SendMessage(ctx context.Context, message provider.Message) error {
	if s.translation {
		return provider.UnsupportedRealtimeOperation("text input for Gemini Live Translation")
	}
	text := message.Text()
	if text == "" {
		return errors.New("gemini live: text message is empty")
	}
	if message.Role != provider.MessageRoleUser {
		return fmt.Errorf("gemini live: interactive message role %q is unsupported", message.Role)
	}
	// Text triggers its own turn even when audio VAD is disabled. Activity
	// markers belong to audio; wrapping text in them closes Gemini sessions
	// with a failed-precondition error.
	return s.send(ctx, map[string]any{"realtimeInput": map[string]any{"text": text}})
}

func (s *geminiRealtimeSession) beginManualActivity(ctx context.Context) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.manualActivity {
		return nil
	}
	if err := s.send(ctx, map[string]any{"realtimeInput": map[string]any{"activityStart": map[string]any{}}}); err != nil {
		return err
	}
	s.manualActivity = true
	return nil
}

func (s *geminiRealtimeSession) endManualActivity(ctx context.Context) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if !s.manualActivity {
		return nil
	}
	if err := s.send(ctx, map[string]any{"realtimeInput": map[string]any{"activityEnd": map[string]any{}}}); err != nil {
		return err
	}
	s.manualActivity = false
	return nil
}

func (s *geminiRealtimeSession) SendToolResult(ctx context.Context, id, output string) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	name := s.toolNames[id]
	if id == "" || name == "" {
		return errors.New("gemini live: unknown tool call id")
	}
	var result any = output
	if raw := jsontext.Value(output); raw.IsValid() {
		result = raw
	}
	if err := s.send(ctx, map[string]any{"toolResponse": map[string]any{"functionResponses": []map[string]any{{
		"id": id, "name": name, "response": map[string]any{"result": result},
	}}}}); err != nil {
		return err
	}
	delete(s.toolNames, id)
	return nil
}

func (s *geminiRealtimeSession) DeleteItem(context.Context, string) error {
	// The Live API has no operation that removes earlier conversation turns.
	return provider.UnsupportedRealtimeOperation("conversation.item.delete")
}

func (s *geminiRealtimeSession) TruncateOutput(context.Context, string, time.Duration) error {
	// Gemini applies barge-in to its conversation when realtime activity starts.
	return nil
}

func (s *geminiRealtimeSession) Respond(context.Context, *provider.RealtimeResponseOptions) error {
	// realtimeInput text/audio, activityEnd, and tool responses trigger turns.
	return nil
}

func (s *geminiRealtimeSession) Interrupt(ctx context.Context) error {
	if !s.clientContentInterrupt {
		return provider.UnsupportedRealtimeOperation("explicit response interruption for this Gemini Live model")
	}
	// ClientContent interrupts an in-flight generation. Its turns field is
	// optional, so this does not add a synthetic user message to history.
	return s.send(ctx, map[string]any{"clientContent": map[string]any{"turnComplete": false}})
}

func (s *geminiRealtimeSession) Events() <-chan provider.RealtimeEvent { return s.events }

func (s *geminiRealtimeSession) Close() error {
	var result error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.cancel()
		deadline := time.Now().Add(time.Second)
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline)
		result = s.conn.Close()
	})
	return result
}

func (s *geminiRealtimeSession) send(ctx context.Context, event any) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.closed.Load() {
		return errors.New("gemini live: session is closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = s.conn.SetWriteDeadline(deadline)
		defer s.conn.SetWriteDeadline(time.Time{})
	}
	if err := s.conn.WriteJSON(event); err != nil {
		return fmt.Errorf("gemini live: write event: %w", err)
	}
	return nil
}

func (s *geminiRealtimeSession) receive() {
	defer close(s.events)
	ready := false
	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			if !ready {
				s.signalReady(fmt.Errorf("gemini live: read setupComplete: %w", err))
			}
			var networkError net.Error
			if s.translationEnding.Load() && !s.closed.Load() && (websocket.IsCloseError(err, websocket.CloseNormalClosure) || (errors.As(err, &networkError) && networkError.Timeout())) {
				s.emit(provider.RealtimeEvent{Type: provider.RealtimeEventResponseDone, StopReason: "completed"})
			} else if !s.closed.Load() {
				s.emit(provider.RealtimeEvent{Type: provider.RealtimeEventError, Err: fmt.Errorf("gemini live: read event: %w", err)})
			}
			return
		}

		var message geminiServerMessage
		if err := json.Unmarshal(data, &message); err != nil {
			s.emit(provider.RealtimeEvent{Type: provider.RealtimeEventError, Err: fmt.Errorf("gemini live: decode event: %w", err)})
			continue
		}
		if message.SetupComplete != nil && !ready {
			ready = true
			s.signalReady(nil)
			continue
		}
		for _, event := range s.translate(message) {
			s.emit(event)
		}
	}
}

func (s *geminiRealtimeSession) signalReady(err error) {
	select {
	case s.ready <- err:
	default:
	}
}

func (s *geminiRealtimeSession) emit(event provider.RealtimeEvent) {
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

type geminiServerMessage struct {
	SetupComplete *struct{} `json:"setupComplete"`
	ServerContent *struct {
		ModelTurn *struct {
			Parts []struct {
				Text       string `json:"text"`
				InlineData *struct {
					Data     string `json:"data"`
					MimeType string `json:"mimeType"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"modelTurn"`
		TurnComplete              bool                 `json:"turnComplete"`
		Interrupted               bool                 `json:"interrupted"`
		InteractionStatus         string               `json:"interactionStatus"`
		InputTranscription        *geminiTranscription `json:"inputTranscription"`
		InterimInputTranscription *geminiTranscription `json:"interimInputTranscription"`
		OutputTranscription       *geminiTranscription `json:"outputTranscription"`
	} `json:"serverContent"`
	ToolCall *struct {
		FunctionCalls []struct {
			ID   string         `json:"id"`
			Name string         `json:"name"`
			Args jsontext.Value `json:"args"`
		} `json:"functionCalls"`
	} `json:"toolCall"`
	ToolCallCancellation *struct {
		IDs []string `json:"ids"`
	} `json:"toolCallCancellation"`
	VoiceActivity *struct {
		Type string `json:"voiceActivityType"`
	} `json:"voiceActivity"`
	UsageMetadata *struct {
		PromptTokenCount    int `json:"promptTokenCount"`
		ResponseTokenCount  int `json:"responseTokenCount"`
		PromptTokensDetails []struct {
			Modality   string `json:"modality"`
			TokenCount int    `json:"tokenCount"`
		} `json:"promptTokensDetails"`
		ResponseTokensDetails []struct {
			Modality   string `json:"modality"`
			TokenCount int    `json:"tokenCount"`
		} `json:"responseTokensDetails"`
	} `json:"usageMetadata"`
}

type geminiTranscription struct {
	Text         string `json:"text"`
	LanguageCode string `json:"languageCode"`
}

func (s *geminiRealtimeSession) translate(message geminiServerMessage) []provider.RealtimeEvent {
	if s.translation {
		return s.translateAudio(message)
	}
	var events []provider.RealtimeEvent
	usageEmitted := false
	appendUsage := func() {
		if usageEmitted || message.UsageMetadata == nil {
			return
		}
		usage := &provider.RealtimeUsage{InputTokens: message.UsageMetadata.PromptTokenCount, OutputTokens: message.UsageMetadata.ResponseTokenCount}
		for _, detail := range message.UsageMetadata.PromptTokensDetails {
			switch strings.ToUpper(detail.Modality) {
			case "AUDIO":
				usage.InputAudioTokens += detail.TokenCount
			case "TEXT":
				usage.InputTextTokens += detail.TokenCount
			}
		}
		for _, detail := range message.UsageMetadata.ResponseTokensDetails {
			switch strings.ToUpper(detail.Modality) {
			case "AUDIO":
				usage.OutputAudioTokens += detail.TokenCount
			case "TEXT":
				usage.OutputTextTokens += detail.TokenCount
			}
		}
		events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventUsage, ResponseID: s.responseID, Usage: usage})
		usageEmitted = true
	}
	if message.VoiceActivity != nil {
		events = append(events, s.translateVoiceActivity(message.VoiceActivity.Type)...)
	}
	if message.ServerContent != nil {
		content := message.ServerContent
		if content.InteractionStatus != "" {
			s.interactionStatus = content.InteractionStatus
		}
		if content.InterimInputTranscription != nil && content.InterimInputTranscription.Text != "" {
			events = append(events, provider.RealtimeEvent{
				Type: provider.RealtimeEventInputTranscriptionPreview,
				Text: content.InterimInputTranscription.Text, Stage: provider.RealtimeGenerationSpeculative,
			})
		}
		if content.InputTranscription != nil && content.InputTranscription.Text != "" {
			if s.inputActivity {
				// inputTranscription is a finalized snapshot. Hold it only until the
				// matching activity-end so OpenAI's committed/item ordering remains
				// intact; do not wait for the assistant's turnComplete.
				s.pendingInputText = content.InputTranscription.Text
			} else {
				events = append(events, s.finalizeInput(content.InputTranscription.Text)...)
			}
		}
		if content.ModelTurn != nil {
			for _, part := range content.ModelTurn.Parts {
				if part.InlineData != nil && part.InlineData.Data != "" {
					events = append(events, s.ensureAssistant(provider.RealtimeContentAudio)...)
					audio, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
					if err != nil {
						events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventError, Err: fmt.Errorf("gemini live: decode audio: %w", err)})
					} else {
						events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventAudioDelta, ResponseID: s.responseID, ContentID: s.assistantContentID, ItemID: s.assistantItemID, Audio: audio})
					}
				}
				if part.Text != "" {
					events = append(events, s.ensureAssistant(provider.RealtimeContentText)...)
					events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventTextDelta, ResponseID: s.responseID, ContentID: s.assistantContentID, ItemID: s.assistantItemID, Text: part.Text})
				}
			}
		}
		if content.OutputTranscription != nil && content.OutputTranscription.Text != "" {
			events = append(events, s.ensureAssistant(provider.RealtimeContentAudio)...)
			events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventTextDelta, ResponseID: s.responseID, ContentID: s.assistantContentID, ItemID: s.assistantItemID, Text: content.OutputTranscription.Text})
		}
		if content.Interrupted {
			events = append(events, s.ensureResponse()...)
			s.interrupted = true
			events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventInterrupted, ResponseID: s.responseID})
			events = append(events, s.finishAssistant()...)
		}
		if content.TurnComplete || content.InteractionStatus == "IDLE" {
			if s.inputActivity {
				events = append(events, s.translateVoiceActivity("ACTIVITY_END")...)
			} else {
				events = append(events, s.flushPendingInput()...)
			}
			events = append(events, s.finishInput()...)
			// Thinking models can finish an utterance while background work
			// continues. Only IDLE (or interruption) finishes that response.
			// Models without interactionStatus retain turnComplete semantics.
			if s.interactionStatus != "IN_PROGRESS" || s.interrupted {
				events = append(events, s.finishAssistant()...)
				if s.responseID != "" {
					appendUsage()
					stopReason := "completed"
					if s.interrupted {
						stopReason = "interrupted"
					}
					events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventResponseDone, ResponseID: s.responseID, StopReason: stopReason})
				}
				s.resetResponse()
			}
		}
	}

	if message.ToolCall != nil {
		events = append(events, s.finishAssistant()...)
		events = append(events, s.ensureResponse()...)
		blocking := false
		defaultAsync := s.asyncTools == provider.AsyncByDefault || s.asyncTools == provider.AsyncOnly
		for _, call := range message.ToolCall.FunctionCalls {
			async := provider.ToolAsync(s.options.Tools, call.Name, defaultAsync)
			blocking = blocking || !async
			args := call.Args
			if len(args) == 0 || string(args) == "null" {
				args = jsontext.Value("{}")
			}
			arguments, err := json.Marshal(args)
			if err != nil {
				arguments = []byte("{}")
			}
			s.stateMu.Lock()
			s.toolNames[call.ID] = call.Name
			s.stateMu.Unlock()
			contentID := "tool_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			itemID := "item_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			events = append(events,
				provider.RealtimeEvent{Type: provider.RealtimeEventContentStarted, ResponseID: s.responseID, ContentID: contentID, ItemID: itemID, ContentType: provider.RealtimeContentTool, Role: provider.MessageRoleAssistant},
				provider.RealtimeEvent{Type: provider.RealtimeEventToolCall, ResponseID: s.responseID, ContentID: contentID, ItemID: itemID, ToolCall: &provider.ToolCall{ID: call.ID, Name: call.Name, Arguments: string(arguments), Async: async}},
				provider.RealtimeEvent{Type: provider.RealtimeEventContentDone, ResponseID: s.responseID, ContentID: contentID, ItemID: itemID, ContentType: provider.RealtimeContentTool},
			)
		}
		// Non-blocking calls may be followed by more speech in this turn.
		// Each call is already available at output_item.done.
		if blocking {
			appendUsage()
			events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventResponseDone, ResponseID: s.responseID, StopReason: "tool_call"})
			s.resetResponse()
		}
	}

	if message.ToolCallCancellation != nil && len(message.ToolCallCancellation.IDs) > 0 {
		// Cancellation is scoped to the named calls and accompanies an actual
		// interrupted server turn. Remove them so a late result is rejected, but
		// do not manufacture a second response/audio interruption event.
		s.stateMu.Lock()
		for _, id := range message.ToolCallCancellation.IDs {
			delete(s.toolNames, id)
		}
		s.stateMu.Unlock()
	}
	appendUsage()
	return events
}

func (s *geminiRealtimeSession) translateAudio(message geminiServerMessage) []provider.RealtimeEvent {
	content := message.ServerContent
	if content == nil {
		return nil
	}
	var events []provider.RealtimeEvent
	if content.ModelTurn != nil {
		for _, part := range content.ModelTurn.Parts {
			if part.InlineData == nil || part.InlineData.Data == "" {
				continue
			}
			audio, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
			if err != nil {
				events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventError, Err: fmt.Errorf("gemini live: decode audio: %w", err)})
				continue
			}
			s.translationAudioBytes += int64(len(audio))
			elapsed := time.Duration(s.translationAudioBytes) * time.Second / (24000 * 2)
			events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventAudioDelta, Role: provider.MessageRoleAssistant, Audio: audio, AudioEnd: elapsed})
		}
	}
	elapsed := time.Duration(s.translationAudioBytes) * time.Second / (24000 * 2)
	if transcript := content.InputTranscription; transcript != nil && transcript.Text != "" {
		events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventTextDelta, Role: provider.MessageRoleUser, Text: transcript.Text, AudioEnd: elapsed})
	}
	if transcript := content.OutputTranscription; transcript != nil && transcript.Text != "" {
		events = append(events, provider.RealtimeEvent{Type: provider.RealtimeEventTextDelta, Role: provider.MessageRoleAssistant, Text: transcript.Text, AudioEnd: elapsed})
	}
	return events
}

func (s *geminiRealtimeSession) translateVoiceActivity(activityType string) []provider.RealtimeEvent {
	switch strings.ToUpper(activityType) {
	case "ACTIVITY_START":
		if s.inputActivity {
			return nil
		}
		s.inputActivity = true
		s.pendingInputText = ""
		s.inputItemID = "item_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		s.inputContentID = ""
		s.inputOpen = false
		return []provider.RealtimeEvent{{
			Type: provider.RealtimeEventInputSpeechStarted, ItemID: s.inputItemID,
		}}

	case "ACTIVITY_END":
		if !s.inputActivity && s.inputItemID == "" {
			return s.flushPendingInput()
		}
		itemID := s.inputItemID
		if itemID == "" {
			itemID = "item_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			s.inputItemID = itemID
		}
		s.inputActivity = false
		events := []provider.RealtimeEvent{
			{Type: provider.RealtimeEventInputSpeechStopped, ItemID: itemID},
			{Type: provider.RealtimeEventInputCommitted, ItemID: itemID},
		}
		return append(events, s.flushPendingInput()...)
	}
	return nil
}

func (s *geminiRealtimeSession) finalizeInput(text string) []provider.RealtimeEvent {
	if text == "" {
		return nil
	}
	events := s.ensureInput()
	events = append(events, provider.RealtimeEvent{
		Type: provider.RealtimeEventTextDelta, ContentID: s.inputContentID,
		ItemID: s.inputItemID, Text: text,
	})
	return append(events, s.finishInput()...)
}

func (s *geminiRealtimeSession) flushPendingInput() []provider.RealtimeEvent {
	text := s.pendingInputText
	s.pendingInputText = ""
	return s.finalizeInput(text)
}

func (s *geminiRealtimeSession) ensureResponse() []provider.RealtimeEvent {
	if s.responseID != "" {
		return nil
	}
	s.responseID = "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	return []provider.RealtimeEvent{{Type: provider.RealtimeEventResponseStarted, ResponseID: s.responseID}}
}

func (s *geminiRealtimeSession) ensureAssistant(contentType provider.RealtimeContentType) []provider.RealtimeEvent {
	events := s.ensureResponse()
	if s.assistantOpen {
		return events
	}
	s.assistantItemID = "item_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	s.assistantContentID = "content_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	s.assistantType = contentType
	s.assistantOpen = true
	return append(events, provider.RealtimeEvent{Type: provider.RealtimeEventContentStarted, ResponseID: s.responseID, ContentID: s.assistantContentID, ItemID: s.assistantItemID, ContentType: contentType, Role: provider.MessageRoleAssistant, Stage: provider.RealtimeGenerationFinal})
}

func (s *geminiRealtimeSession) ensureInput() []provider.RealtimeEvent {
	if s.inputOpen {
		return nil
	}
	if s.inputItemID == "" {
		s.inputItemID = "item_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	s.inputContentID = "content_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	s.inputOpen = true
	return []provider.RealtimeEvent{{Type: provider.RealtimeEventContentStarted, ContentID: s.inputContentID, ItemID: s.inputItemID, ContentType: provider.RealtimeContentText, Role: provider.MessageRoleUser, Stage: provider.RealtimeGenerationFinal}}
}

func (s *geminiRealtimeSession) finishAssistant() []provider.RealtimeEvent {
	if !s.assistantOpen {
		return nil
	}
	s.assistantOpen = false
	return []provider.RealtimeEvent{{Type: provider.RealtimeEventContentDone, ResponseID: s.responseID, ContentID: s.assistantContentID, ItemID: s.assistantItemID, ContentType: s.assistantType}}
}

func (s *geminiRealtimeSession) finishInput() []provider.RealtimeEvent {
	if !s.inputOpen {
		return nil
	}
	s.inputOpen = false
	return []provider.RealtimeEvent{{Type: provider.RealtimeEventContentDone, ContentID: s.inputContentID, ItemID: s.inputItemID, ContentType: provider.RealtimeContentText}}
}

func (s *geminiRealtimeSession) resetResponse() {
	s.responseID = ""
	s.assistantItemID = ""
	s.assistantContentID = ""
	s.assistantType = ""
	s.assistantOpen = false
	s.interrupted = false
}
