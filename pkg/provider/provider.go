package provider

import (
	"bytes"
	"errors"
	"strconv"
)

type Model struct {
	ID string
}

type File struct {
	Name string

	Content     []byte
	ContentType string // Raw mono PCM16 carries its rate here, e.g. audio/pcm;rate=16000.
	// ImageDetail selects the image resolution profile when supported.
	ImageDetail ImageDetail
}

// URI returns the reference carried in Content for URI-only media.
func (f File) URI() string {
	if bytes.HasPrefix(f.Content, []byte("https://")) || bytes.HasPrefix(f.Content, []byte("http://")) || bytes.HasPrefix(f.Content, []byte("gs://")) {
		return string(f.Content)
	}
	return ""
}

// PCMRate reads the MIME parameters of a raw mono PCM16 input.
func PCMRate(params map[string]string) (int, error) {
	if channels := params["channels"]; channels != "" && channels != "1" {
		return 0, errors.New("PCM audio must be mono")
	}
	rate, err := strconv.Atoi(params["rate"])
	if err != nil || rate < 8000 || rate > 48000 {
		return 0, errors.New("PCM audio requires a sample rate from 8000 to 48000 Hz")
	}
	return rate, nil
}

// ImageDetail selects how much visual detail a provider uses for an image.
type ImageDetail string

const (
	ImageDetailDefault  ImageDetail = ""
	ImageDetailAuto     ImageDetail = "auto"
	ImageDetailLow      ImageDetail = "low"
	ImageDetailHigh     ImageDetail = "high"
	ImageDetailOriginal ImageDetail = "original"
)

func (d ImageDetail) Valid() bool {
	switch d {
	case ImageDetailDefault, ImageDetailAuto, ImageDetailLow, ImageDetailHigh, ImageDetailOriginal:
		return true
	default:
		return false
	}
}

// AdditionalTools declares tools at a particular point in a Responses history.
type AdditionalTools struct {
	ID    string
	Tools []Tool
}

type Tool struct {
	// InputScoped marks a request-wide fallback for a positional declaration.
	InputScoped bool
	Kind        ToolKind

	// Dialect disambiguates built-in tools sharing a name across protocols
	// ("computer"). Empty means the backend's own dialect.
	Dialect string

	Name      string
	Namespace string

	Description string

	Strict   *bool
	Deferred *bool // Load the schema on discovery.
	Async    *bool // Allow a later result. Nil keeps the provider default.

	Execution  string
	Parameters map[string]any

	Tools []Tool

	Format  *ToolFormat
	Display *Display

	MaxCharacters  int
	MaxWaitSeconds *int
}

type ToolFormat struct {
	Type       string
	Syntax     string
	Definition string
}

type ToolKind string

const (
	ToolKindFunction   ToolKind = ""
	ToolKindCustom     ToolKind = "custom"
	ToolKindTextEditor ToolKind = "text_editor"
	ToolKindComputer   ToolKind = "computer"
	ToolKindShell      ToolKind = "shell"
	ToolKindToolSearch ToolKind = "tool_search"
	ToolKindWait       ToolKind = "wait"
	ToolKindHosted     ToolKind = "hosted"
)

type Display struct {
	EnableZoom bool
	Width      int
	Height     int

	// Environment is "browser" / "ubuntu" / "windows" / "mac" for the OpenAI
	// Responses computer tool. Anthropic's computer tool ignores it.
	Environment string
}

// ToolResultStatus describes one result. Only a running result leaves the
// call open for further updates on the same ID.
type ToolResultStatus uint8

const (
	ToolResultCompleted ToolResultStatus = iota // The zero value is a successful final result.
	ToolResultRunning
	ToolResultFailed
)

type ToolResult struct {
	ID     string
	Kind   ToolKind
	Status ToolResultStatus

	// Some APIs also accept a named function output without a call ID.
	// A name alone cannot identify a pending asynchronous call.
	Name      string
	Namespace string

	// Execution is set on tool_search_output results to indicate "server"
	// (hosted) or "client" (BYOT) execution.
	Execution string

	// Payload carries opaque JSON for tool kinds with structured result data
	// (tool_search_output's `tools` array, computer_call_output's
	// acknowledged safety checks).
	Payload []byte

	Parts []Part
}

// Part is leaf content inside a tool result, reasoning content, or a summary.
// Either Text or File is set; File covers image / audio / pdf / other
// media via its ContentType.
type Part struct {
	// Index identifies a streamed part within its containing array. Deltas at
	// the same index extend that part; accumulated arrays retain part order.
	Index int

	Text string
	File *File

	// ToolReference names a discovered tool in a client result. Text holds
	// the equivalent for backends that only accept ordinary tool results.
	ToolReference string
}

// Schema requests structured output. Nil Properties selects JSON object
// mode. A schema name is only a label and never selects a format.
type Schema struct {
	Name        string
	Description string

	Strict *bool

	Properties map[string]any
}

// Usage reports token counts in a provider-neutral form. InputTokens and
// OutputTokens are inclusive totals: InputTokens counts every prompt token
// (including cached ones), and OutputTokens counts every generated token
// (including reasoning ones). The remaining fields are subsets of those totals:
//
//	CacheReadInputTokens + CacheCreationInputTokens <= InputTokens
//	*ReasoningTokens <= OutputTokens (when reported)
//
// Each provider's mapping normalizes its native shape to this convention so the
// server handlers can translate to any wire format without per-provider quirks.
type Usage struct {
	InputTokens  int
	OutputTokens int

	// Provider-reported execution metadata, independent of requested speed.
	ServiceTier  string
	InferenceGeo string

	// ReasoningTokens is nil when the provider did not report a breakdown.
	// A non-nil zero means reasoning usage was measured as zero.
	ReasoningTokens *int

	CacheReadInputTokens     int
	CacheCreationInputTokens int
	CacheWriteTokensDetails  *CacheWriteTokensDetails
}

type CacheWriteTokensDetails struct {
	StandardTokens int
	ExtendedTokens int
}

// Merge combines cumulative usage snapshots, preserving optional breakdowns
// when later chunks update only totals or another field.
func (u *Usage) Merge(src *Usage) {
	if src == nil {
		return
	}
	u.InputTokens = max(u.InputTokens, src.InputTokens)
	u.OutputTokens = max(u.OutputTokens, src.OutputTokens)
	u.CacheReadInputTokens = max(u.CacheReadInputTokens, src.CacheReadInputTokens)
	if src.ServiceTier != "" {
		u.ServiceTier = src.ServiceTier
	}
	if src.InferenceGeo != "" {
		u.InferenceGeo = src.InferenceGeo
	}
	if n := src.ReasoningTokens; n != nil && (u.ReasoningTokens == nil || *n > *u.ReasoningTokens) {
		u.ReasoningTokens = new(*n)
	}
	u.MergeCacheWrites(src.CacheCreationInputTokens, src.CacheWriteTokensDetails)
}

func (u *Usage) MergeCacheWrites(total int, details *CacheWriteTokensDetails) {
	if total < u.CacheCreationInputTokens {
		return
	}
	if total > u.CacheCreationInputTokens {
		u.CacheCreationInputTokens = total
		u.CacheWriteTokensDetails = nil
	}
	if details != nil && details.StandardTokens+details.ExtendedTokens == total {
		u.CacheWriteTokensDetails = new(*details)
	}
}

func (u *Usage) HasReasoningTokens() bool {
	return u != nil && u.ReasoningTokens != nil
}
