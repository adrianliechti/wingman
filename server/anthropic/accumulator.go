package anthropic

import (
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/server/internal/stream"
)

// StreamEventType represents the type of streaming event
type StreamEventType string

const (
	StreamEventMessageStart      StreamEventType = "message_start"
	StreamEventContentBlockStart StreamEventType = "content_block_start"
	StreamEventContentBlockDelta StreamEventType = "content_block_delta"
	StreamEventContentBlockStop  StreamEventType = "content_block_stop"
	StreamEventMessageDelta      StreamEventType = "message_delta"
	StreamEventMessageStop       StreamEventType = "message_stop"
	StreamEventError             StreamEventType = "error"
)

// StreamEvent represents a streaming event with its data
type StreamEvent struct {
	Type StreamEventType

	// For message_start
	Message *Message

	// For content_block_start/stop
	Index        int
	ContentBlock *ContentBlock

	// For content_block_delta
	Delta *Delta

	// For message_delta
	MessageDelta *MessageDelta
	DeltaUsage   *DeltaUsage

	// For error events
	Error      *Error
	RequestID  string
	RetryAfter time.Duration

	// The accumulated completion (available on final events)
	Completion *provider.Completion
}

// StreamEventHandler is called for each streaming event
type StreamEventHandler func(event StreamEvent) error

// StreamingAccumulator manages streaming state and emits events
type StreamingAccumulator struct {
	handler     StreamEventHandler
	accumulator provider.CompletionAccumulator
	replay      stream.ReasoningBuffer

	// Configuration
	messageID string
	model     string

	// State tracking
	started    bool
	final      *provider.Completion
	stopReason StopReason

	// Content blocks may interleave; deltas are routed to stable indexes
	// and open blocks are closed on Complete
	nextBlockIndex int
	openBlocks     []int

	textID    string
	textIndex int

	thinkingID     string
	thinkingIndex  int
	thinkingSigned bool

	compactionID    string
	compactionIndex int

	tools          []provider.Tool
	toolIndexByID  map[string]int
	toolCallsByID  map[string]*provider.ToolCall
	lastToolCallID string
}

// NewStreamingAccumulator creates a new StreamingAccumulator with an event handler
func NewStreamingAccumulator(messageID, model string, handler StreamEventHandler) *StreamingAccumulator {
	return &StreamingAccumulator{
		handler:   handler,
		messageID: messageID,
		model:     model,

		textIndex:       -1,
		thinkingIndex:   -1,
		compactionIndex: -1,

		toolIndexByID: make(map[string]int),
		toolCallsByID: make(map[string]*provider.ToolCall),

		stopReason: StopReasonEndTurn,
	}
}

func (s *StreamingAccumulator) startBlock(block *ContentBlock, preserve ...int) (int, error) {
	// Anthropic-facing tool calls may arrive interleaved from another provider.
	// Keep existing tool blocks open while another tool starts so later argument
	// deltas remain enclosed by that block's start/stop events.
	openBlocks := append([]int(nil), s.openBlocks...)
	for _, open := range openBlocks {
		if slices.Contains(preserve, open) {
			continue
		}
		if block.Type == "tool_use" && s.isToolBlock(open) {
			continue
		}

		if err := s.stopBlock(open); err != nil {
			return 0, err
		}
	}

	index := s.nextBlockIndex
	s.nextBlockIndex++

	s.openBlocks = append(s.openBlocks, index)

	return index, s.emitEvent(StreamEvent{
		Type:         StreamEventContentBlockStart,
		Index:        index,
		ContentBlock: block,
	})
}

func (s *StreamingAccumulator) isToolBlock(index int) bool {
	for _, toolIndex := range s.toolIndexByID {
		if toolIndex == index {
			return true
		}
	}

	return false
}

func (s *StreamingAccumulator) isBlockOpen(index int) bool {
	return slices.Contains(s.openBlocks, index)
}

func (s *StreamingAccumulator) stopBlock(index int) error {
	found := false

	for i, open := range s.openBlocks {
		if open == index {
			s.openBlocks = append(s.openBlocks[:i], s.openBlocks[i+1:]...)
			found = true
			break
		}
	}

	if !found {
		return nil
	}

	if s.textIndex == index {
		s.textIndex = -1
	}

	if s.thinkingIndex == index {
		s.thinkingIndex = -1
	}

	if s.compactionIndex == index {
		s.compactionIndex = -1
	}

	for id, toolIndex := range s.toolIndexByID {
		if toolIndex == index {
			call := s.toolCallsByID[id]
			if err := validateToolUse(call, s.tools, s.final); err != nil {
				return err
			}
			if call != nil && call.Namespace != "" {
				// Client toolsets deliver exactly one complete input delta per member.
				returnErr := s.emitEvent(StreamEvent{Type: StreamEventContentBlockDelta, Index: index, Delta: &Delta{Type: "input_json_delta", PartialJSON: provider.NormalizeToolCallArguments(*call).Arguments}})
				if returnErr != nil {
					return returnErr
				}
			}
			break
		}
	}

	return s.emitEvent(StreamEvent{
		Type:  StreamEventContentBlockStop,
		Index: index,
	})
}

// Add processes a completion chunk and emits appropriate events
func (s *StreamingAccumulator) Add(c provider.Completion) error {
	// Emit message_start on first add
	if !s.started {
		s.started = true

		// Get input tokens from first chunk if available
		inputTokens, outputTokens := 0, 0
		var serviceTier, inferenceGeo string
		var outputTokensDetails *OutputTokensDetails
		var cacheReadInputTokens, cacheCreationInputTokens int
		if c.Usage != nil {
			inputTokens = anthropicInputTokens(c.Usage)
			outputTokens = c.Usage.OutputTokens
			serviceTier, inferenceGeo = c.Usage.ServiceTier, c.Usage.InferenceGeo
			if c.Usage.ReasoningTokens != nil {
				outputTokensDetails = &OutputTokensDetails{ThinkingTokens: *c.Usage.ReasoningTokens}
			}
			cacheReadInputTokens = c.Usage.CacheReadInputTokens
			cacheCreationInputTokens = c.Usage.CacheCreationInputTokens
		}

		if err := s.emitEvent(StreamEvent{
			Type: StreamEventMessageStart,
			Message: &Message{
				ID:   s.messageID,
				Type: "message",
				Role: "assistant",

				Model:   s.model,
				Content: []ContentBlock{},

				Usage: Usage{
					Speed:        speedFromTier(c.Tier),
					InputTokens:  inputTokens,
					OutputTokens: outputTokens,
					ServiceTier:  serviceTier,
					InferenceGeo: inferenceGeo,

					OutputTokensDetails: outputTokensDetails,

					CacheReadInputTokens:     cacheReadInputTokens,
					CacheCreationInputTokens: cacheCreationInputTokens,
					CacheCreation:            cacheCreation(c.Usage),
				},
			},
		}); err != nil {
			return err
		}
	}

	// Update model if provided
	if c.Model != "" {
		s.model = c.Model
	}

	if err := s.accumulator.AddStream(c); err != nil {
		return err
	}
	return s.addContent(s.replay.Add(c))
}

func (s *StreamingAccumulator) addContent(parts []provider.Content) error {
	for _, content := range parts {
		// A new message item starts a new text block, matching the
		// non-streaming response, which emits one text block per item.
		if content.MessageID != "" && content.MessageID != s.textID {
			if s.textIndex >= 0 {
				if err := s.stopBlock(s.textIndex); err != nil {
					return err
				}
			}

			s.textID = content.MessageID
		}

		if content.Compaction != nil && (content.Compaction.Content != "" || content.Compaction.Signature != "") {
			block := toContentBlocks([]provider.Content{content})[0]
			if block.Signature != "" {
				// On-demand compaction arrives whole in content_block_start.
				index, err := s.startBlock(&block)
				if err != nil {
					return err
				}
				if err := s.stopBlock(index); err != nil {
					return err
				}
				continue
			}
			if s.compactionIndex >= 0 && content.Compaction.ID != "" && s.compactionID != "" && content.Compaction.ID != s.compactionID {
				if err := s.stopBlock(s.compactionIndex); err != nil {
					return err
				}

				s.compactionIndex = -1
			}

			if s.compactionIndex < 0 {
				index, err := s.startBlock(&ContentBlock{
					Type: "compaction",
				})

				if err != nil {
					return err
				}

				s.compactionIndex = index
				s.compactionID = content.Compaction.ID
			}

			if err := s.emitEvent(StreamEvent{
				Type:  StreamEventContentBlockDelta,
				Index: s.compactionIndex,
				Delta: &Delta{
					Type:             "compaction_delta",
					Content:          content.Compaction.Content,
					EncryptedContent: content.Compaction.Signature,
				},
			}); err != nil {
				return err
			}
		}

		if content.Reasoning != nil && content.Reasoning.Redacted && content.Reasoning.Signature != "" {
			index, err := s.startBlock(&ContentBlock{
				Type: "redacted_thinking",
				Data: content.Reasoning.Signature,
			})

			if err != nil {
				return err
			}

			if err := s.stopBlock(index); err != nil {
				return err
			}
		}

		var reasoningText, reasoningSummary string
		if content.Reasoning != nil {
			reasoningText, reasoningSummary = content.Reasoning.Text(), content.Reasoning.SummaryText()
		}
		if content.Reasoning != nil && !content.Reasoning.Redacted && (reasoningText != "" || reasoningSummary != "" || content.Reasoning.Signature != "") {
			reasoning := content.Reasoning
			// Gemini can deliver an opaque signature after the answer text.
			// Keep that text open until the signature block is complete so
			// block-oriented clients finish on the answer, not empty thinking.
			lateSignature := s.thinkingIndex < 0 && s.textIndex >= 0 && reasoningText == "" && reasoningSummary == "" && reasoning.Signature != ""
			preserveText := -1
			if lateSignature {
				preserveText = s.textIndex
			}

			// A signature ends a thinking block unless its item continues; a new ID starts the next item
			signedEnd := s.thinkingSigned && (reasoning.ID == "" || reasoning.ID != s.thinkingID)
			if s.thinkingIndex >= 0 && (signedEnd || (reasoning.ID != "" && s.thinkingID != "" && reasoning.ID != s.thinkingID)) {
				if err := s.stopBlock(s.thinkingIndex); err != nil {
					return err
				}

				s.thinkingIndex = -1
			}

			if s.thinkingIndex < 0 {
				index, err := s.startBlock(&ContentBlock{
					Type:      "thinking",
					Thinking:  "",
					Signature: "",
				}, preserveText)

				if err != nil {
					return err
				}

				s.thinkingIndex = index
				s.thinkingID = reasoning.ID
				s.thinkingSigned = false
			}

			if reasoning.ID != "" && s.thinkingID == "" {
				s.thinkingID = reasoning.ID
			}

			// OpenAI-backed reasoning arrives as Summary deltas with empty Text
			if thinking := reasoningText; thinking != "" || reasoningSummary != "" {
				if thinking == "" {
					thinking = reasoningSummary
				}

				if err := s.emitEvent(StreamEvent{
					Type:  StreamEventContentBlockDelta,
					Index: s.thinkingIndex,
					Delta: &Delta{
						Type:     "thinking_delta",
						Thinking: thinking,
					},
				}); err != nil {
					return err
				}
			}

			if reasoning.Signature != "" {
				s.thinkingSigned = true

				id := reasoning.ID
				if id == "" {
					id = s.thinkingID
				}

				if err := s.emitEvent(StreamEvent{
					Type:  StreamEventContentBlockDelta,
					Index: s.thinkingIndex,
					Delta: &Delta{
						Type:      "signature_delta",
						Signature: provider.WrapReasoningID(id, reasoning.Signature),
					},
				}); err != nil {
					return err
				}
			}
			if lateSignature {
				if err := s.stopBlock(s.thinkingIndex); err != nil {
					return err
				}
			}
		}

		// Refusal text has no Anthropic block type; stream it as text
		if text := content.Text + content.Refusal; text != "" || content.TextPresent {
			if s.textIndex < 0 {
				index, err := s.startBlock(&ContentBlock{
					Type: "text",
					Text: new(""),
				})

				if err != nil {
					return err
				}

				s.textIndex = index
			}
			if text != "" {
				if err := s.emitEvent(StreamEvent{
					Type:  StreamEventContentBlockDelta,
					Index: s.textIndex,
					Delta: &Delta{
						Type: "text_delta",
						Text: text,
					},
				}); err != nil {
					return err
				}
			}
		}

		if content.ToolCall != nil {
			hosted := content.ToolCall.IsHostedSearch()
			if !hosted {
				s.stopReason = StopReasonToolUse
			}

			id := content.ToolCall.ID

			if id == "" {
				id = s.lastToolCallID
			}

			if id == "" {
				id = generateToolUseID()
			}

			index, found := s.toolIndexByID[id]
			state := s.toolCallsByID[id]
			if state == nil {
				state = &provider.ToolCall{ID: id}
				s.toolCallsByID[id] = state
			}
			if content.ToolCall.Kind != "" {
				state.Kind = content.ToolCall.Kind
			}
			if content.ToolCall.Namespace != "" {
				state.Namespace = content.ToolCall.Namespace
			}
			if content.ToolCall.Name != "" {
				state.Name = content.ToolCall.Name
			}
			if content.ToolCall.Execution != "" {
				state.Execution = content.ToolCall.Execution
			}
			state.Arguments += content.ToolCall.Arguments

			if !found {
				var err error
				block := &ContentBlock{
					Type:        "tool_use",
					ID:          id,
					Name:        state.Name,
					ToolsetName: state.Namespace,
					Input:       map[string]any{},
					Caller:      &BlockCaller{Type: "direct"},
				}
				if hosted {
					block = &toContentBlocks([]provider.Content{content})[0]
					block.Input = map[string]any{}
				}
				index, err = s.startBlock(block)

				if err != nil {
					return err
				}

				s.toolIndexByID[id] = index
			} else if !s.isBlockOpen(index) {
				return fmt.Errorf("tool_use block %d received a delta after content_block_stop", index)
			}

			s.lastToolCallID = id

			if content.ToolCall.Arguments != "" && state.Namespace == "" {
				if err := s.emitEvent(StreamEvent{
					Type:  StreamEventContentBlockDelta,
					Index: index,
					Delta: &Delta{
						Type:        "input_json_delta",
						PartialJSON: content.ToolCall.Arguments,
					},
				}); err != nil {
					return err
				}
			}
		}
		if content.ToolResult != nil && content.ToolResult.Kind == provider.ToolKindHosted {
			if err := s.webResult(content.ToolResult); err != nil {
				return err
			}
		}
		if content.ToolResult != nil && content.ToolResult.Kind == provider.ToolKindToolSearch && content.ToolResult.Execution != "client" {
			if callIndex, found := s.toolIndexByID[content.ToolResult.ID]; found {
				if err := s.stopBlock(callIndex); err != nil {
					return err
				}
			}
			block := toContentBlocks([]provider.Content{content})[0]
			index, err := s.startBlock(&block)
			if err != nil {
				return err
			}
			if err := s.stopBlock(index); err != nil {
				return err
			}
		}
	}

	return nil
}

// Complete signals that streaming is done and emits final events
func (s *StreamingAccumulator) Complete() error {
	if !s.started {
		if err := s.Add(provider.Completion{}); err != nil {
			return err
		}
	}

	result := s.accumulator.Result()
	if result.Status == provider.CompletionStatusFailed {
		return completionFailure(result)
	}
	s.final = result

	if err := s.addContent(s.replay.Finish()); err != nil {
		return err
	}

	// Close all open content blocks
	for len(s.openBlocks) > 0 {
		if err := s.stopBlock(s.openBlocks[0]); err != nil {
			return err
		}
	}

	// Determine final stop reason from accumulated result
	s.stopReason = toStopReason(result)

	var inputTokens, outputTokens int
	var cacheReadInputTokens, cacheCreationInputTokens int
	var outputTokensDetails *OutputTokensDetails
	if result.Usage != nil {
		// Derive uncached input after all usage fields have been merged. A
		// later cache-only update can reduce this count, including to zero.
		inputTokens = anthropicInputTokens(result.Usage)
		outputTokens = result.Usage.OutputTokens
		cacheReadInputTokens = result.Usage.CacheReadInputTokens
		cacheCreationInputTokens = result.Usage.CacheCreationInputTokens

		if result.Usage.ReasoningTokens != nil {
			outputTokensDetails = &OutputTokensDetails{
				ThinkingTokens: *result.Usage.ReasoningTokens,
			}
		}
	}

	// Send message_delta with stop_reason and usage
	stopDetails := (*StopDetails)(nil)
	if s.stopReason == StopReasonRefusal {
		stopDetails = &StopDetails{Type: "refusal"}

		if result.StopDetails != nil {
			stopDetails.Category = result.StopDetails.Category
			stopDetails.Explanation = result.StopDetails.Explanation
		}
	}

	messageDelta := &MessageDelta{
		StopReason:  s.stopReason,
		StopDetails: stopDetails,
	}

	if s.stopReason == StopReasonStopSequence {
		messageDelta.StopSequence = &result.StopSequence
	}
	if err := s.emitEvent(StreamEvent{
		Type:         StreamEventMessageDelta,
		MessageDelta: messageDelta,
		DeltaUsage: &DeltaUsage{
			ServerToolUse: webUsage(result.Message),
			InputTokens:   inputTokens,
			OutputTokens:  outputTokens,

			OutputTokensDetails: outputTokensDetails,

			CacheReadInputTokens:     cacheReadInputTokens,
			CacheCreationInputTokens: cacheCreationInputTokens,
		},
		Completion: result,
	}); err != nil {
		return err
	}

	// Send message_stop
	if err := s.emitEvent(StreamEvent{
		Type:       StreamEventMessageStop,
		Completion: result,
	}); err != nil {
		return err
	}

	return nil
}

// Error emits an error event
func (s *StreamingAccumulator) Error(err error) error {
	if writeErr := s.addContent(s.replay.Finish()); writeErr != nil {
		return writeErr
	}
	_, failure := errorResponse(err, http.StatusBadGateway)
	return s.emitEvent(StreamEvent{
		Type:       StreamEventError,
		Error:      &failure.Error,
		RequestID:  failure.RequestID,
		RetryAfter: provider.RetryAfterFromError(err),
	})
}

// Result returns the accumulated completion
func (s *StreamingAccumulator) Result() *provider.Completion {
	return s.accumulator.Result()
}

func (s *StreamingAccumulator) emitEvent(event StreamEvent) error {
	if s.handler != nil {
		return s.handler(event)
	}
	return nil
}
