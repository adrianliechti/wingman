package provider

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Realtime opens a stateful, bidirectional audio session with a provider.
// Protocol handlers translate their wire events to and from this interface.
type Realtime interface {
	Defaults() RealtimeOptions
	RealtimeCapabilities() RealtimeCapabilities
	Connect(ctx context.Context, options *RealtimeOptions) (RealtimeSession, error)
}

// RealtimeSession is a live provider session. Implementations must allow Events
// to be consumed while input methods are being called.
type RealtimeSession interface {
	Update(ctx context.Context, options *RealtimeOptions) error

	SendAudio(ctx context.Context, audio []byte) error
	CommitAudio(ctx context.Context) error
	ClearAudio(ctx context.Context) error
	SendMessage(ctx context.Context, message Message) error
	SendToolResult(ctx context.Context, id, output string) error
	TruncateOutput(ctx context.Context, itemID string, audioEnd time.Duration) error
	DeleteItem(ctx context.Context, itemID string) error

	Respond(ctx context.Context, options *RealtimeResponseOptions) error
	Interrupt(ctx context.Context) error

	Events() <-chan RealtimeEvent
	Close() error
}

// RealtimeCapabilities describes operations whose native behavior differs
// between stateful providers. Wire adapters can use it to avoid inventing
// acknowledgements that a provider will emit itself.
type RealtimeCapabilities struct {
	AsyncTools AsyncToolSupport

	// Dedicated transcription and translation models cannot be selected as the
	// default conversational model, even when registered under an arbitrary alias.
	TranscriptionOnly bool
	TranslationOnly   bool

	SessionUpdates      bool
	AudioBufferClearing bool
	ResponseRequests    bool
	Interruption        bool
	InputActivityEvents bool
}

var ErrRealtimeUnsupported = errors.New("realtime operation is unsupported")

func UnsupportedRealtimeOperation(operation string) error {
	return fmt.Errorf("%w: %s", ErrRealtimeUnsupported, operation)
}

type RealtimeOptions struct {
	Instructions string

	MaxTokens *int

	Tools      []Tool
	ToolChoice ToolChoice

	Truncation *RealtimeTruncation

	// Transcription and translation sessions set Input and only the output
	// modality or language; conversations configure both sides.
	Input  RealtimeInputOptions
	Output RealtimeOutputOptions

	// History is sent before interactive input starts. Providers whose native
	// protocol has a dedicated history phase can therefore preserve ordering.
	History []Message
}

// ToolAsync resolves the optional flag for a realtime function. A caller
// can use the model's default, or false to check for explicit opt-in.
func ToolAsync(tools []Tool, name string, fallback bool) bool {
	for i := range tools {
		if t := &tools[i]; t.Name == name && t.Async != nil {
			return *t.Async
		}
	}
	return fallback
}

// RealtimeInputOptions configures the audio the client streams in.
type RealtimeInputOptions struct {
	Audio RealtimeAudioFormat

	// TurnDetection is nil to keep the provider's native default, which
	// Defaults declares when the provider knows it. RealtimeTurnDetectionNone
	// turns detection off so the client commits each turn.
	TurnDetection *RealtimeTurnDetection

	// Transcription is nil when the input is not transcribed.
	Transcription  *RealtimeTranscription
	NoiseReduction RealtimeNoiseReduction
}

// RealtimeOutputOptions configures what the provider produces.
type RealtimeOutputOptions struct {
	Modalities []RealtimeModality

	Audio RealtimeAudioFormat
	Voice string

	// Transcription requests a transcript of the output audio.
	Transcription bool

	// Language is the target language of a translation.
	Language string
}

type RealtimeResponseOptions struct {
	Instructions string

	OutputModalities []RealtimeModality

	MaxTokens *int

	// Tools replaces the session tools when it is not nil.
	Tools       []Tool
	ToolOptions *ToolOptions

	ReasoningOptions *ReasoningOptions

	OutOfBand bool

	// Input replaces the conversation as context when it is not nil. A
	// message with only an ID references an existing conversation item.
	Input []Message
}

type RealtimeModality string

const (
	RealtimeModalityText  RealtimeModality = "text"
	RealtimeModalityAudio RealtimeModality = "audio"
)

type RealtimeTurnDetection struct {
	Type              RealtimeTurnDetectionType
	Eagerness         string
	Threshold         *float32
	PrefixPadding     time.Duration
	SilenceDuration   time.Duration
	IdleTimeout       time.Duration
	CreateResponse    bool
	InterruptResponse bool
}

type RealtimeTurnDetectionType string

const (
	RealtimeTurnDetectionNone     RealtimeTurnDetectionType = "none"
	RealtimeTurnDetectionServer   RealtimeTurnDetectionType = "server_vad"
	RealtimeTurnDetectionSemantic RealtimeTurnDetectionType = "semantic_vad"
)

// Disabled reports whether turn detection is explicitly off. Nil is not
// disabled: it defers to the provider's default.
func (t *RealtimeTurnDetection) Disabled() bool {
	return t != nil && t.Type == RealtimeTurnDetectionNone
}

type RealtimeTranscription struct {
	Model     string
	Language  string
	Languages []string
	Prompt    string
	Delay     string
}

type RealtimeNoiseReduction string

const (
	RealtimeNoiseReductionNear RealtimeNoiseReduction = "near_field"
	RealtimeNoiseReductionFar  RealtimeNoiseReduction = "far_field"
)

type RealtimeTruncation struct {
	Disabled              bool
	RetentionRatio        *float32
	PostInstructionTokens *int
}

type RealtimeAudioFormat struct {
	Encoding   RealtimeAudioEncoding
	SampleRate int
	SampleSize int
	Channels   int
}

type RealtimeAudioEncoding string

const (
	RealtimeAudioPCM  RealtimeAudioEncoding = "pcm"
	RealtimeAudioPCMU RealtimeAudioEncoding = "pcmu"
	RealtimeAudioPCMA RealtimeAudioEncoding = "pcma"
)

type RealtimeEventType string

const (
	RealtimeEventResponseStarted    RealtimeEventType = "response_started"
	RealtimeEventContentStarted     RealtimeEventType = "content_started"
	RealtimeEventTextDelta          RealtimeEventType = "text_delta"
	RealtimeEventAudioDelta         RealtimeEventType = "audio_delta"
	RealtimeEventToolCall           RealtimeEventType = "tool_call"
	RealtimeEventContentDone        RealtimeEventType = "content_done"
	RealtimeEventResponseDone       RealtimeEventType = "response_done"
	RealtimeEventUsage              RealtimeEventType = "usage"
	RealtimeEventInterrupted        RealtimeEventType = "interrupted"
	RealtimeEventInputSpeechStarted RealtimeEventType = "input_speech_started"
	RealtimeEventInputSpeechStopped RealtimeEventType = "input_speech_stopped"
	RealtimeEventInputCommitted     RealtimeEventType = "input_committed"
	RealtimeEventInputCleared       RealtimeEventType = "input_cleared"
	// RealtimeEventInputTranscriptionPreview carries a replaceable, speculative
	// transcript snapshot. It is deliberately distinct from TextDelta: providers
	// such as Gemini revise these hypotheses, so treating them as append-only
	// text would corrupt the final transcript.
	RealtimeEventInputTranscriptionPreview RealtimeEventType = "input_transcription_preview"
	RealtimeEventInputTranscriptionFailed  RealtimeEventType = "input_transcription_failed"
	RealtimeEventInputTranscriptionSegment RealtimeEventType = "input_transcription_segment"
	RealtimeEventInputTimeoutTriggered     RealtimeEventType = "input_timeout_triggered"
	RealtimeEventRateLimits                RealtimeEventType = "rate_limits"
	RealtimeEventError                     RealtimeEventType = "error"
)

type RealtimeContentType string

const (
	RealtimeContentText  RealtimeContentType = "text"
	RealtimeContentAudio RealtimeContentType = "audio"
	RealtimeContentTool  RealtimeContentType = "tool"
)

type RealtimeGenerationStage string

const (
	RealtimeGenerationFinal       RealtimeGenerationStage = "final"
	RealtimeGenerationSpeculative RealtimeGenerationStage = "speculative"
)

type RealtimeEvent struct {
	Type RealtimeEventType

	ResponseID     string
	ContentID      string
	ItemID         string
	PreviousItemID string

	// OutOfBand marks a started response that is not part of the conversation.
	OutOfBand bool

	ContentType RealtimeContentType
	Role        MessageRole
	Stage       RealtimeGenerationStage

	Text  string
	Audio []byte

	ToolCall   *ToolCall
	Usage      *RealtimeUsage
	RateLimits []RealtimeRateLimit

	// TranscriptionUsage is separate from generation usage: an auxiliary ASR
	// model may be billed independently of the conversational model. Providers
	// that report only aggregate usage should leave this nil.
	TranscriptionUsage *RealtimeTranscriptionUsage

	AudioStart time.Duration
	AudioEnd   time.Duration

	ContentIndex int
	SegmentID    string
	Speaker      string
	SegmentStart float64
	SegmentEnd   float64

	StopReason string

	// Error contains provider-agnostic, client-safe metadata for error events.
	// Err retains the diagnostic upstream error and may contain request IDs or
	// other details that should be logged rather than sent over the wire.
	Error *RealtimeError
	Err   error
}

// RealtimeError is the normalized error contract shared by realtime
// providers and protocol adapters. Type and Code follow the target wire
// protocol when the upstream exposes them; Message is safe to show to users.
type RealtimeError struct {
	Type    string
	Code    string
	Message string
	Param   string
	EventID string
}

type RealtimeRateLimit struct {
	Name       string
	Limit      int
	Remaining  int
	ResetAfter time.Duration
}

type RealtimeUsage struct {
	InputTokens  int
	OutputTokens int

	InputTextTokens  int
	InputAudioTokens int

	OutputTextTokens  int
	OutputAudioTokens int
}

// RealtimeTranscriptionUsage describes one completed transcription. Exactly one
// field is set when usage is known; neither is set when the provider omitted it.
type RealtimeTranscriptionUsage struct {
	Tokens        *RealtimeUsage
	AudioDuration *time.Duration
}
