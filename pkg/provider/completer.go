package provider

import (
	"context"
	"iter"
	"maps"
	"strings"
)

type Completer interface {
	Complete(ctx context.Context, messages []Message, options *CompleteOptions) iter.Seq2[*Completion, error]
}

type Message struct {
	// ID identifies the message as an item of a stateful realtime session so
	// a client can refer to it later, e.g. to delete it. Empty elsewhere.
	ID   string
	Role MessageRole
	// Phase labels an assistant message item (commentary or final answer) in
	// replayed history and in SplitMessages results. Streamed parts carry
	// their phase on Content instead.
	Phase MessagePhase

	Content []Content
}

func SystemMessage(content string) Message {
	return Message{
		Role: MessageRoleSystem,

		Content: []Content{
			{
				Text: content,
			},
		},
	}
}

func UserMessage(content string) Message {
	return Message{
		Role: MessageRoleUser,

		Content: []Content{
			{
				Text: content,
			},
		},
	}
}

func AssistantMessage(content string) Message {
	return Message{
		Role: MessageRoleAssistant,

		Content: []Content{
			{
				Text: content,
			},
		},
	}
}

func ToolMessage(id, content string) Message {
	return Message{
		Role: MessageRoleUser,

		Content: []Content{
			{
				ToolResult: &ToolResult{
					ID:    id,
					Parts: []Part{{Text: content}},
				},
			},
		},
	}
}

// Text reads all text blocks of this message, including commentary.
// Use Completion.Text to select the final answer from an accumulated response.
func (m Message) Text() string {
	return m.joinText(func(c Content) string { return c.Text })
}

func (m Message) Refusal() string {
	return m.joinText(func(c Content) string { return c.Refusal })
}

// Explicit text blocks are paragraphs. Runs of the same streamed message
// can straddle a reasoning item or tool call without adding any text.
func (m Message) joinText(value func(Content) string) string {
	var result strings.Builder
	for _, c := range m.Content {
		if text := value(c); text != "" {
			if result.Len() > 0 && !c.continuation {
				result.WriteString("\n\n")
			}
			result.WriteString(text)
		}
	}
	return result.String()
}

func (m Message) ToolCalls() []ToolCall {
	var calls []ToolCall

	for _, c := range m.Content {
		if c.ToolCall != nil {
			calls = append(calls, *c.ToolCall)
		}
	}

	return calls
}

// HasCallerToolCalls excludes searches already handled by the gateway.
func (m Message) HasCallerToolCalls() bool {
	for _, part := range m.Content {
		if part.ToolCall != nil && !part.ToolCall.IsHostedSearch() && part.ToolCall.Kind != ToolKindHosted {
			return true
		}
	}
	return false
}

func (m Message) ToolResult() (*ToolResult, bool) {
	for _, c := range m.Content {
		if c.ToolResult != nil {
			return c.ToolResult, true
		}
	}

	return nil, false
}

func TextContent(val string) Content {
	return Content{
		Text: val,
	}
}

func FileContent(val *File) Content {
	return Content{
		File: val,
	}
}

func RefusalContent(val string) Content {
	return Content{
		Refusal: val,
	}
}

func ToolCallContent(val ToolCall) Content {
	return Content{
		ToolCall: &val,
	}
}

func ToolResultContent(val ToolResult) Content {
	return Content{
		ToolResult: &val,
	}
}

func ReasoningContent(val Reasoning) Content {
	return Content{
		Reasoning: &val,
	}
}

func CompactionContent(val Compaction) Content {
	return Content{
		Compaction: &val,
	}
}

func CompactionTriggerContent() Content {
	return Content{CompactionTrigger: true}
}

func ConfigurationUpdateContent(val ConfigurationUpdate) Content {
	return Content{
		ConfigurationUpdate: &val,
	}
}

func InstructionsContent(val Instructions) Content {
	return Content{Instructions: &val}
}

type Content struct {
	// continuation joins anonymous streamed text when reading the message as a string.
	continuation bool

	// MessageID identifies the assistant message item a text or refusal part
	// belongs to, the way Reasoning.ID and ToolCall.ID identify theirs. In a
	// stream, a part with a new ID starts a new item and ID-less parts join
	// the current one; an accumulated result keeps the IDs so SplitMessages
	// can restore the items. Phase is metadata of the item and may be empty.
	MessageID string
	Phase     MessagePhase

	// CacheControl marks the end of a reusable prompt prefix. Providers honor
	// it in explicit cache mode; with implicit caching their automatic prefix
	// cache already covers everything before it.
	CacheControl *CacheControl

	Text string
	// JSON preserves typed decision evidence; Text holds its fallback rendering.
	JSON string
	// TextPresent distinguishes an explicit empty output_text part from a
	// message-start marker that has not produced any content yet.
	TextPresent bool
	Refusal     string
	File        *File

	Reasoning         *Reasoning
	Compaction        *Compaction
	CompactionTrigger bool

	Instructions        *Instructions
	ConfigurationUpdate *ConfigurationUpdate
	AdditionalTools     *AdditionalTools

	ToolCall   *ToolCall
	ToolResult *ToolResult
}

type MessageRole string

const (
	MessageRoleSystem    MessageRole = "system"
	MessageRoleUser      MessageRole = "user"
	MessageRoleAssistant MessageRole = "assistant"
)

type MessagePhase string

const (
	MessagePhaseCommentary  MessagePhase = "commentary"
	MessagePhaseFinalAnswer MessagePhase = "final_answer"
)

type ToolCall struct {
	ID string
	// Async allows a later result. It does not say whether the call has finished.
	Async bool

	Kind ToolKind

	Name      string
	Namespace string

	Execution string

	Arguments string
}

func (c ToolCall) IsHostedSearch() bool {
	return c.Kind == ToolKindToolSearch && c.Execution != "client"
}

type ToolChoice string

const (
	ToolChoiceAuto ToolChoice = "auto"
	ToolChoiceAny  ToolChoice = "any"
	ToolChoiceNone ToolChoice = "none"
)

type ToolOptions struct {
	Allowed []string

	Choice ToolChoice

	// Forward the native single-call control where available. Backends without
	// that capability retain best-effort behavior, including agent tool loops.
	DisableParallelToolCalls bool
}

type OutputOptions struct {
	Verbosity  Verbosity
	Modalities []OutputModality
}

type OutputModality string

const (
	OutputText  OutputModality = "text"
	OutputImage OutputModality = "image"
	OutputAudio OutputModality = "audio"
	OutputVideo OutputModality = "video"
)

// ReasoningOptions has two axes, mirroring the backends that separate them:
// Type switches thinking on (adaptive) or off, Effort sets how hard the model
// works. Type "" leaves the backend default; Effort "" leaves the level to the
// backend. An Effort without a Type raises effort on Claude without enabling
// thinking, and selects the reasoning level on OpenAI and Gemini, which have
// no separate switch.
type ReasoningOptions struct {
	Type ReasoningType

	Effort  Effort
	Context ReasoningContext

	IncludeUpdates   bool
	IncludeSummary   bool
	IncludeSignature bool
}

type ReasoningContext string

const (
	ReasoningContextAuto        ReasoningContext = "auto"
	ReasoningContextCurrentTurn ReasoningContext = "current_turn"
	ReasoningContextAllTurns    ReasoningContext = "all_turns"
)

// HostedTool is an explicitly registered, request-scoped handler. Only a
// completed call on a declared top-level function can reach this handler.
type HostedTool func(context.Context, ToolCall, []Content) (ToolResult, error)

type CompleteOptions struct {
	Tier             Tier
	SafetyIdentifier *string

	MaxTokens *int
	Stop      []string

	Tools       []Tool
	ToolOptions *ToolOptions
	HostedTools map[string]HostedTool `json:"-"`
	ToolDecider Decider               `json:"-"` // Optional default model for ranking search matches.

	ReasoningOptions *ReasoningOptions
	OutputOptions    *OutputOptions
	Schema           *Schema

	TruncationOptions *TruncationOptions
	CompactionOptions *CompactionOptions
	CacheOptions      *CacheOptions
}

type CompletionStatus string

const (
	CompletionStatusCompleted  CompletionStatus = "completed"
	CompletionStatusIncomplete CompletionStatus = "incomplete"
	CompletionStatusFailed     CompletionStatus = "failed"
	CompletionStatusRefused    CompletionStatus = "refused"
)

// StopReason preserves the provider's native completion boundary when it has
// semantics that CompletionStatus alone cannot represent.
type StopReason string

const (
	StopReasonEndTurn         StopReason = "end_turn"
	StopReasonMaxTokens       StopReason = "max_tokens"
	StopReasonStopSequence    StopReason = "stop_sequence"
	StopReasonToolUse         StopReason = "tool_use"
	StopReasonPauseTurn       StopReason = "pause_turn"
	StopReasonCompaction      StopReason = "compaction"
	StopReasonRefusal         StopReason = "refusal"
	StopReasonContextExceeded StopReason = "context_exceeded"
)

type Completion struct {
	ID    string
	Model string

	// Tier is the effective tier reported by the backend, not the
	// request preference. Empty means the backend did not report a tier.
	Tier Tier
	// Reasoning is the effective context mode reported by the provider.
	Reasoning ReasoningContext

	// ReasoningSnapshots refreshes previously streamed items by provider ID.
	ReasoningSnapshots ReasoningSnapshots

	// ToolStatuses records per-call outcomes by call ID at the turn boundary.
	// A truncated turn can contain both finished and unfinished calls.
	ToolStatuses map[string]CompletionStatus

	// InputTransformations records reasoning items the provider withheld from the model.
	// Nil means the provider did not report this metadata.
	InputTransformations *[]InputTransformation

	Status       CompletionStatus
	StopReason   StopReason
	StopDetails  *StopDetails
	StopSequence string
	EndTurn      *bool

	Message *Message

	// Output replaces the assembled assistant content at the response boundary.
	// Nil retains streamed content. A supplied empty slice clears it.
	Output []Content

	Usage *Usage
}

type InputTransformation struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Reason string `json:"reason"`
	Type   string `json:"type"`
}

type StopDetails struct {
	Type string

	Category    string
	Explanation string
}

type ReasoningType string

const (
	ReasoningTypeDisabled ReasoningType = "disabled"
	ReasoningTypeAdaptive ReasoningType = "adaptive"
)

type Effort string

const (
	EffortMinimal Effort = "minimal"
	EffortLow     Effort = "low"
	EffortMedium  Effort = "medium"
	EffortHigh    Effort = "high"
	EffortXHigh   Effort = "xhigh"
	EffortMax     Effort = "max"
)

func EffortFromBudget(budget *int) Effort {
	if budget == nil {
		return EffortMedium
	}
	switch {
	case *budget < 0:
		return EffortMedium
	case *budget == 0:
		return ""
	case *budget <= 4096:
		return EffortLow
	case *budget <= 16384:
		return EffortMedium
	default:
		return EffortHigh
	}
}

type Verbosity string

const (
	VerbosityLow    Verbosity = "low"
	VerbosityMedium Verbosity = "medium"
	VerbosityHigh   Verbosity = "high"
)

type Reasoning struct {
	ID string

	Content []Part
	Summary []Part

	Signature string

	// Redacted marks an encrypted reasoning item (e.g. Anthropic
	// redacted_thinking); Signature carries the opaque data blob.
	Redacted bool
}

// ReasoningSnapshots is keyed by the provider's reasoning item ID.
type ReasoningSnapshots map[string]Reasoning

// Apply preserves streamed fields that a provider omits from its terminal copy.
func (snapshots ReasoningSnapshots) Apply(r Reasoning) Reasoning {
	if final, ok := snapshots[r.ID]; ok {
		if final.Content != nil {
			r.Content = final.Content
		}
		if final.Summary != nil {
			r.Summary = final.Summary
		}
		if final.Signature != "" {
			r.Signature = final.Signature
		}
	}
	return r
}

// Merge adds other's items to snapshots. One stream can carry several upstream
// responses, such as the turns of an agent, each with its own terminal copies.
func (snapshots ReasoningSnapshots) Merge(other ReasoningSnapshots) ReasoningSnapshots {
	if len(other) == 0 {
		return snapshots
	}
	if snapshots == nil {
		snapshots = make(ReasoningSnapshots, len(other))
	}
	maps.Copy(snapshots, other)
	return snapshots
}

// TextParts wraps non-empty scalar text. Empty native parts must be represented
// explicitly as Part values; an absent scalar must not create a replay placeholder.
func TextParts(texts ...string) []Part {
	var parts []Part
	for _, text := range texts {
		if text != "" {
			parts = append(parts, Part{Index: len(parts), Text: text})
		}
	}
	return parts
}

func (r Reasoning) Text() string        { return textPartsText(r.Content) }
func (r Reasoning) SummaryText() string { return textPartsText(r.Summary) }

func textPartsText(parts []Part) string {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0].Text
	}
	var text strings.Builder
	for _, part := range parts {
		text.WriteString(part.Text)
	}
	return text.String()
}

type Compaction struct {
	ID string

	Content string

	Signature string
}

type ConfigurationUpdate struct {
	ReasoningEffort Effort
}

type CompactionOptions struct {
	Trigger   bool
	Threshold int
}

type TruncationOptions struct {
	Mode TruncationMode
}

type TruncationMode string

const (
	TruncationModeDefault  TruncationMode = ""
	TruncationModeAuto     TruncationMode = "auto"
	TruncationModeDisabled TruncationMode = "disabled"
)

type CacheOptions struct {
	Key       string
	Retention CacheRetention
	Mode      CacheMode
}

type CacheRetention string

const (
	CacheRetentionDefault  CacheRetention = ""
	CacheRetentionStandard CacheRetention = "standard"
	CacheRetentionExtended CacheRetention = "extended"
)

type CacheMode string

const (
	CacheModeImplicit CacheMode = ""
	CacheModeExplicit CacheMode = "explicit"
)

type CacheControl struct {
	Retention CacheRetention
}

// SplitMessages restores the message items of an accumulated assistant
// response. A text or refusal part whose MessageID differs from the current
// item's starts a new item. Reasoning and tool calls stay with the item they
// were streamed with. Messages without identified parts come back as is.
func (m Message) SplitMessages() []Message {
	var messages []Message

	current := Message{Role: m.Role, Phase: m.Phase}
	currentID := ""
	filled := false

	for _, content := range m.Content {
		part := content.Text != "" || content.TextPresent || content.Refusal != ""

		if part && content.MessageID != "" && content.MessageID != currentID {
			if filled {
				messages = append(messages, current)
				current = Message{Role: m.Role}
				filled = false
			}

			currentID = content.MessageID
			current.Phase = content.Phase
		}

		current.Content = append(current.Content, content)
		filled = filled || part
	}

	if len(current.Content) > 0 || len(messages) == 0 {
		messages = append(messages, current)
	}

	return messages
}
