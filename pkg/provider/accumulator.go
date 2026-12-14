package provider

import (
	"errors"
	"slices"
	"strings"
)

type CompletionAccumulator struct {
	id    string
	model string
	tier  Tier
	usage *Usage

	status       CompletionStatus
	stopReason   StopReason
	stopDetails  *StopDetails
	stopSequence string
	endTurn      *bool

	reasoningContext     ReasoningContext
	inputTransformations *[]InputTransformation

	role     MessageRole
	messages []*accumulatedMessage

	reasonings         []*accumulatedReasoning
	reasoningSnapshots ReasoningSnapshots

	compactions []Compaction
	files       []Content

	toolCall     string
	toolCalls    []ToolCall
	toolStatuses map[string]CompletionStatus
	toolResults  []ToolResult

	contentOrder []accumulatedContentRef
	output       []Content
}

type accumulatedMessage struct {
	id    string
	phase MessagePhase

	hasText bool

	text    strings.Builder
	refusal strings.Builder
}

// NormalizeToolCallArguments returns well-formed arguments for a finalized
// tool call. A function call that streamed no argument bytes must surface as
// "{}" — empty strings fail JSON parsing in clients and tool runtimes.
// Custom (grammar) tools take free-form text where empty input is valid.
func NormalizeToolCallArguments(call ToolCall) ToolCall {
	if call.Arguments == "" && call.Kind != ToolKindCustom {
		call.Arguments = "{}"
	}

	return call
}

type accumulatedContentKind int

const (
	accumulatedContentReasoning accumulatedContentKind = iota
	accumulatedContentCompaction
	accumulatedContentFile
	accumulatedContentText
	accumulatedContentRefusal
	accumulatedContentToolCall
	accumulatedContentToolResult
)

type accumulatedContentRef struct {
	kind  accumulatedContentKind
	index int
}

// AddStream is for protocols that can append but cannot replace output.
// A terminal Responses snapshot may revise already delivered content. In
// that case the stream must end with an error, never a successful stale turn.
func (a *CompletionAccumulator) AddStream(c Completion) error {
	final := c.Output
	c.Output = nil
	a.Add(c)
	if final == nil {
		return nil
	}
	sent := a.Result().Message
	want := Message{Content: final}
	if sent.Text() != want.Text() || sent.Refusal() != want.Refusal() || !slices.Equal(sent.ToolCalls(), want.ToolCalls()) {
		return errors.New("upstream final output does not match the delivered stream")
	}
	a.output = final
	return nil
}

func (a *CompletionAccumulator) Add(c Completion) {
	if c.ID != "" {
		a.id = c.ID
	}

	if c.Tier != "" {
		a.tier = c.Tier
	}

	if c.Model != "" {
		a.model = c.Model
	}

	if c.Reasoning != "" {
		a.reasoningContext = c.Reasoning
	}

	a.reasoningSnapshots = a.reasoningSnapshots.Merge(c.ReasoningSnapshots)
	if c.ToolStatuses != nil {
		a.toolStatuses = c.ToolStatuses
	}
	if c.Output != nil {
		a.output = c.Output
	}

	if c.InputTransformations != nil {
		a.inputTransformations = c.InputTransformations
	}

	if c.Status != "" {
		a.status = c.Status
	}

	if c.StopReason != "" {
		a.stopReason = c.StopReason
	}

	if c.EndTurn != nil {
		a.endTurn = c.EndTurn
	}

	if c.StopDetails != nil {
		a.stopDetails = c.StopDetails
	}

	if c.StopSequence != "" {
		a.stopSequence = c.StopSequence
	}

	if c.Message != nil {
		if c.Message.Role != "" {
			a.role = c.Message.Role
		}
		for _, c := range c.Message.Content {
			if c.MessageID != "" {
				a.beginMessage(c.MessageID, c.Phase)
			}

			if c.Text != "" || c.TextPresent {
				message := a.currentMessage()

				if !message.hasText {
					a.contentOrder = append(a.contentOrder, accumulatedContentRef{kind: accumulatedContentText, index: len(a.messages) - 1})
					message.hasText = true
				}

				message.text.WriteString(c.Text)
			}

			if c.Refusal != "" {
				message := a.currentMessage()

				if message.refusal.Len() == 0 {
					a.contentOrder = append(a.contentOrder, accumulatedContentRef{kind: accumulatedContentRefusal, index: len(a.messages) - 1})
				}

				message.refusal.WriteString(c.Refusal)
			}

			if c.Reasoning != nil {
				a.addReasoning(c.Reasoning)
			}

			if c.File != nil {
				a.contentOrder = append(a.contentOrder, accumulatedContentRef{kind: accumulatedContentFile, index: len(a.files)})
				a.files = append(a.files, c)
				// Text after a file starts a new part even within the same
				// message ID. Otherwise it would be merged before the file.
				if n := len(a.messages); n > 0 {
					m := a.messages[n-1]
					if m.hasText || m.refusal.Len() > 0 {
						a.messages = append(a.messages, &accumulatedMessage{id: m.id, phase: m.phase})
					}
				}
			}

			if c.Compaction != nil {
				a.addCompaction(c.Compaction)
			}

			if c.ToolCall != nil {
				a.addToolCall(c.ToolCall)
			}
			if c.ToolResult != nil {
				a.contentOrder = append(a.contentOrder, accumulatedContentRef{kind: accumulatedContentToolResult, index: len(a.toolResults)})
				a.toolResults = append(a.toolResults, *c.ToolResult)
			}
		}
	}

	a.usage = c.AccumulateUsage(a.usage)
}

// AccumulateUsage merges a completion into the running token counts.
// A refusal can finish with fewer output tokens than its opening estimate.
func (c *Completion) AccumulateUsage(usage *Usage) *Usage {
	if c.Usage == nil {
		return usage
	}
	if usage == nil {
		usage = &Usage{}
	}
	usage.Merge(c.Usage)
	if c.StopReason == StopReasonRefusal {
		usage.OutputTokens = c.Usage.OutputTokens
	}
	return usage
}

// beginMessage makes the item with the given ID current. A new ID starts an
// item, reusing the current one while it holds no text or refusal, so that
// reasoning and tool calls streamed before the first part stay with it.
func (a *CompletionAccumulator) beginMessage(id string, phase MessagePhase) {
	n := len(a.messages)

	if n > 0 && a.messages[n-1].id == id {
		if phase != "" {
			a.messages[n-1].phase = phase
		}

		return
	}

	if n == 0 || a.messages[n-1].hasText || a.messages[n-1].refusal.Len() > 0 {
		a.messages = append(a.messages, &accumulatedMessage{})
	}

	message := a.messages[len(a.messages)-1]
	message.id = id
	message.phase = phase
}

func (a *CompletionAccumulator) currentMessage() *accumulatedMessage {
	if n := len(a.messages); n > 0 {
		message := a.messages[n-1]
		if message.id != "" || len(a.contentOrder) == 0 {
			return message
		}
		// Without a message ID, an intervening call or reasoning item separates text runs.
		last := a.contentOrder[len(a.contentOrder)-1].kind
		if last == accumulatedContentText || last == accumulatedContentRefusal {
			return message
		}
	}
	message := new(accumulatedMessage)
	a.messages = append(a.messages, message)
	return message
}

type accumulatedReasoning struct {
	Reasoning
	content, summary PartAccumulator
}

func (r *accumulatedReasoning) result() Reasoning {
	result := r.Reasoning
	result.Content, result.Summary = r.content.Parts(), r.summary.Parts()
	return result
}

// Distinct IDs and signed blocks retain separate replay state.
func (a *CompletionAccumulator) addReasoning(r *Reasoning) {
	var target *accumulatedReasoning
	if r.ID != "" {
		for _, entry := range a.reasonings {
			if entry.ID == r.ID {
				target = entry
				break
			}
		}
	} else if !r.Redacted && len(a.reasonings) > 0 && len(a.contentOrder) > 0 && a.contentOrder[len(a.contentOrder)-1].kind == accumulatedContentReasoning {
		last := a.reasonings[len(a.reasonings)-1]
		if !last.Redacted && last.Signature == "" {
			target = last
		}
	}
	if target == nil {
		target = &accumulatedReasoning{ID: r.ID}
		a.reasonings = append(a.reasonings, target)
		a.contentOrder = append(a.contentOrder, accumulatedContentRef{kind: accumulatedContentReasoning, index: len(a.reasonings) - 1})
	}
	target.Redacted = target.Redacted || r.Redacted
	for _, part := range r.Content {
		target.content.Add(part)
	}
	for _, part := range r.Summary {
		target.summary.Add(part)
	}
	if r.Signature != "" {
		target.Signature = r.Signature
	}
}

func (a *CompletionAccumulator) addCompaction(c *Compaction) {
	if c == nil || (c.ID == "" && c.Content == "" && c.Signature == "") {
		return
	}

	var target *Compaction

	if c.ID != "" {
		for i := range a.compactions {
			if a.compactions[i].ID == c.ID {
				target = &a.compactions[i]
				break
			}
		}
	} else if len(a.compactions) > 0 && a.compactions[len(a.compactions)-1].ID == "" {
		target = &a.compactions[len(a.compactions)-1]
	}

	if target == nil {
		a.compactions = append(a.compactions, Compaction{ID: c.ID})
		a.contentOrder = append(a.contentOrder, accumulatedContentRef{kind: accumulatedContentCompaction, index: len(a.compactions) - 1})
		target = &a.compactions[len(a.compactions)-1]
	}

	if c.Content != "" {
		target.Content = c.Content
	}

	if c.Signature != "" {
		target.Signature = c.Signature
	}
}

// Deltas without an ID merge into the most recently seen call.
func (a *CompletionAccumulator) addToolCall(c *ToolCall) {
	targetID := c.ID

	if targetID == "" {
		targetID = a.toolCall
	}

	if targetID == "" {
		return
	}

	var target *ToolCall

	for i := range a.toolCalls {
		if a.toolCalls[i].ID == targetID {
			target = &a.toolCalls[i]
			break
		}
	}

	if target == nil {
		if c.ID == "" {
			return
		}

		a.toolCalls = append(a.toolCalls, ToolCall{ID: c.ID})
		a.contentOrder = append(a.contentOrder, accumulatedContentRef{kind: accumulatedContentToolCall, index: len(a.toolCalls) - 1})
		target = &a.toolCalls[len(a.toolCalls)-1]
	}

	a.toolCall = targetID

	if c.Kind != "" {
		target.Kind = c.Kind
	}

	if c.Name != "" {
		target.Name = c.Name
	}

	if c.Namespace != "" {
		target.Namespace = c.Namespace
	}

	if c.Execution != "" {
		target.Execution = c.Execution
	}

	if c.Async {
		target.Async = true
	}

	target.Arguments += c.Arguments
}

func (a *CompletionAccumulator) content() []Content {
	if a.output != nil {
		return a.output
	}
	var content []Content

	for _, ref := range a.contentOrder {
		switch ref.kind {
		case accumulatedContentReasoning:
			content = append(content, ReasoningContent(a.reasoningSnapshots.Apply(a.reasonings[ref.index].result())))

		case accumulatedContentFile:
			content = append(content, a.files[ref.index])

		case accumulatedContentCompaction:
			content = append(content, CompactionContent(a.compactions[ref.index]))

		case accumulatedContentText, accumulatedContentRefusal:
			m := a.messages[ref.index]
			part := Content{MessageID: m.id, Phase: m.phase, continuation: ref.index > 0 && m.id == "" && a.messages[ref.index-1].id == ""}
			if ref.kind == accumulatedContentText {
				part.Text, part.TextPresent = m.text.String(), m.text.Len() == 0
			} else {
				part.Refusal = m.refusal.String()
			}
			content = append(content, part)

		case accumulatedContentToolCall:
			call := a.toolCalls[ref.index]

			// A truncated call keeps its empty arguments — fabricating "{}"
			// would disguise an aborted call as a valid zero-argument one.
			if a.status != CompletionStatusIncomplete && a.status != CompletionStatusFailed && a.status != CompletionStatusRefused {
				call = NormalizeToolCallArguments(call)
			}

			content = append(content, ToolCallContent(call))
		case accumulatedContentToolResult:
			content = append(content, ToolResultContent(a.toolResults[ref.index]))
		}
	}

	return content
}

func (a *CompletionAccumulator) Result() *Completion {
	return &Completion{
		ID:        a.id,
		Model:     a.model,
		Reasoning: a.reasoningContext,
		Tier:      a.tier,

		InputTransformations: a.inputTransformations,
		ToolStatuses:         a.toolStatuses,

		Status:       a.status,
		StopReason:   a.stopReason,
		StopDetails:  a.stopDetails,
		StopSequence: a.stopSequence,
		EndTurn:      a.endTurn,

		Message: &Message{
			Role:    a.role,
			Content: a.content(),
		},

		Usage: a.usage,
	}
}
