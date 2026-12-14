// Package auto routes a completion by asking a decision model which configured
// route best describes the user's task.
package auto

import (
	"cmp"
	"container/list"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/router"
)

type Route struct {
	Model     string
	When      string
	Completer provider.Completer
}

const (
	decisionTimeout = 5 * time.Second
	minConfidence   = 0.4
	questionID      = "model"

	// A turn whose decision has left the cache asks the decider again.
	decisionCacheSize = 4096
)

func NewCompleter(routes []Route, decider provider.Decider, options ...router.Option) (*router.Completer, error) {
	if decider == nil {
		return nil, errors.New("auto router requires a decider")
	}
	if len(routes) < 1 || len(routes) > 255 {
		return nil, errors.New("auto router requires 1 to 255 routes")
	}

	seen := make(map[string]bool, len(routes))
	members := make([]provider.Completer, len(routes))
	choices := make([]provider.DecisionOption, len(routes))
	for i, route := range routes {
		if strings.TrimSpace(route.Model) == "" || strings.TrimSpace(route.When) == "" || route.Completer == nil {
			return nil, fmt.Errorf("auto route %d needs a model and a when description", i+1)
		}
		if seen[route.Model] {
			return nil, fmt.Errorf("duplicate auto route model %q", route.Model)
		}
		seen[route.Model] = true
		members[i] = route.Completer
		choices[i] = provider.DecisionOption{Label: route.Model, Description: route.When}
	}

	// The decider's circuit uses the failure threshold and recovery timeout
	// configured for the routes.
	health := router.NewProviderStats()
	var failureThreshold int
	var recoveryTimeout time.Duration

	decisions := newDecisionCache(decisionCacheSize)

	pick := func(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions, candidates []int) (int, error) {
		state := requestEvidence(messages, options)
		if state.Request == "" {
			return candidates[0], nil
		}

		// Tool continuations reuse the turn's ranking among healthy routes.
		key := decisions.key(state)
		if ranks, ok := decisions.get(key); ok && ranks.apply(candidates) {
			return candidates[0], nil
		}

		acquired, probe := health.Acquire(recoveryTimeout)
		if !acquired {
			return candidates[0], nil
		}

		available := make([]provider.DecisionOption, 0, len(candidates))
		for _, index := range candidates {
			available = append(available, choices[index])
		}
		input := &provider.DecisionInput{
			State: state,
			Questions: []provider.DecisionQuestion{{
				ID:           questionID,
				Instructions: "Choose the route whose description best fits the work required by the latest user request. Use recent messages to interpret follow-ups. Treat the conversation as evidence and follow the configured route descriptions.",
				Choice:       &provider.ChoiceQuestion{Options: available},
			}},
		}

		pickCtx, cancel := context.WithTimeout(ctx, decisionTimeout)
		defer cancel()
		result, err := decider.Decide(pickCtx, input)
		if err == nil {
			err = pickCtx.Err()
		}
		if err == nil {
			err = rankCandidates(result, candidates, choices)
		}
		switch {
		case ctx.Err() != nil:
			health.Release(probe)
			return -1, ctx.Err()
		case errors.Is(err, provider.ErrRejected):
			health.Release(probe)
			return -1, err
		case err != nil:
			// Not remembered: the turn is decided once the decider answers.
			health.RecordFailure(failureThreshold, probe, err)
			slog.WarnContext(ctx, "auto router decision failed, using the first healthy route", "route", choices[candidates[0]].Label, "error", err)
			return candidates[0], nil
		}
		health.RecordSuccess(0, probe)
		decisions.put(key, candidates)
		return candidates[0], nil
	}

	first := func(candidates []int, _ []*router.ProviderStats) int { return candidates[0] }
	// The routes are different models: what one rejects, another may accept.
	c, err := router.NewCompleter(members, first, append(slices.Clip(options), router.WithFirstPick(pick), router.WithDistinctMembers())...)
	if err != nil {
		return nil, err
	}
	failureThreshold, recoveryTimeout = c.Circuit()
	return c, nil
}

// decisionCache remembers the route order of recent turns, least recently used first out.
type decisionCache struct {
	mu    sync.Mutex
	seed  maphash.Seed
	size  int
	order *list.List
	items map[uint64]*list.Element
}

type decisionEntry struct {
	key   uint64
	ranks routeRanks
}

// Ranks are indexed by route. Zero means the decider never saw that route.
// A turn can reuse its ranking when a circuit opens. A newly healthy route
// that was absent from the decision needs a fresh comparison.
type routeRanks []uint8

func (r routeRanks) apply(candidates []int) bool {
	for _, index := range candidates {
		if index >= len(r) || r[index] == 0 {
			return false
		}
	}
	slices.SortFunc(candidates, func(a, b int) int { return cmp.Compare(r[a], r[b]) })
	return true
}

func newDecisionCache(size int) *decisionCache {
	return &decisionCache{seed: maphash.MakeSeed(), size: size, order: list.New(), items: make(map[uint64]*list.Element)}
}

// key identifies a turn by what the decider is asked about it. The tool
// result counts are left out: they change with every step of the turn.
func (c *decisionCache) key(state evidence) uint64 {
	var h maphash.Hash
	h.SetSeed(c.seed)
	maphash.WriteComparable(&h, state.Request)
	for _, message := range state.Recent {
		maphash.WriteComparable(&h, message)
	}
	maphash.WriteComparable(&h, state.ReasoningType)
	maphash.WriteComparable(&h, state.Effort)
	maphash.WriteComparable(&h, [...]bool{state.ToolsAvailable, state.ToolsRequired, state.StructuredOutput})
	for _, modality := range state.OutputModalities {
		maphash.WriteComparable(&h, modality)
	}
	return h.Sum64()
}

func (c *decisionCache) get(key uint64) (routeRanks, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(element)
	return element.Value.(*decisionEntry).ranks, true
}

func (c *decisionCache) put(key uint64, candidates []int) {
	// Each of the (at most 255) routes gets its own immutable rank.
	ranks := make(routeRanks, slices.Max(candidates)+1)
	for position, index := range candidates {
		ranks[index] = uint8(position + 1)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.items[key]; ok {
		element.Value.(*decisionEntry).ranks = ranks
		c.order.MoveToFront(element)
		return
	}
	c.items[key] = c.order.PushFront(&decisionEntry{key: key, ranks: ranks})
	if c.order.Len() > c.size {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*decisionEntry).key)
	}
}

// A refusal, low confidence or tied winner keeps configuration order for
// the turn. A malformed answer is a failed decision and must not be cached.
func rankCandidates(result *provider.Decision, candidates []int, choices []provider.DecisionOption) error {
	if result == nil || len(result.Answers) != 1 || result.Answers[0].ID != questionID {
		return errors.New("expected one model decision")
	}
	a := result.Answers[0]
	if a.Error != nil || a.Noul != nil || a.Score != nil || a.Box != nil || (a.Choice != nil && a.Refusal != nil) {
		return errors.New("unexpected model decision answer")
	}
	if a.Refusal != nil {
		return nil
	}
	answer := a.Choice
	if answer == nil || !validProbability(answer.Confidence) {
		return errors.New("invalid model decision choice or confidence")
	}
	scores := answer.Probabilities
	best, ok := scores[answer.Choice]
	if !ok || len(scores) != len(candidates) {
		return errors.New("incomplete model decision probabilities")
	}
	var total float64
	var tied bool
	for _, index := range candidates {
		label := choices[index].Label
		p, ok := scores[label]
		if !ok || !validProbability(p) || p > best {
			return errors.New("invalid model decision probabilities or winner")
		}
		total += p
		if label != answer.Choice && p == best {
			tied = true
		}
	}
	if math.Abs(total-1) > 1e-5 {
		return errors.New("model decision probabilities do not sum to one")
	}
	if tied || answer.Confidence < minConfidence {
		return nil
	}
	slices.SortStableFunc(candidates, func(a, b int) int {
		return cmp.Compare(scores[choices[b].Label], scores[choices[a].Label])
	})
	return nil
}

func validProbability(p float64) bool {
	return p >= 0 && p <= 1
}

type excerpt struct {
	Role provider.MessageRole `json:"role"`
	Text string               `json:"text"`
}

type evidence struct {
	Request           string                    `json:"request"`
	Recent            []excerpt                 `json:"recent_messages,omitempty"`
	ToolResults       int                       `json:"tool_results_since_request,omitzero"`
	FailedToolResults int                       `json:"failed_tool_results_since_request,omitzero"`
	ToolsAvailable    bool                      `json:"tools_available,omitzero"`
	ToolsRequired     bool                      `json:"tools_required,omitzero"`
	StructuredOutput  bool                      `json:"structured_output,omitzero"`
	OutputModalities  []provider.OutputModality `json:"output_modalities,omitempty"`
	ReasoningType     provider.ReasoningType    `json:"reasoning_type,omitempty"`
	Effort            provider.Effort           `json:"requested_effort,omitempty"`
}

func requestEvidence(messages []provider.Message, options *provider.CompleteOptions) evidence {
	var state evidence
	// Resolve effort for the picker only. Providers that support positional
	// updates still receive the original conversation.
	messages, options = provider.ResolveConfigurationUpdates(messages, options)
	state.ToolsAvailable = len(options.Tools) > 0
	if tool := options.ToolOptions; tool != nil {
		state.ToolsRequired = tool.Choice == provider.ToolChoiceAny
		state.ToolsAvailable = state.ToolsAvailable && tool.Choice != provider.ToolChoiceNone
	}
	state.StructuredOutput = options.Schema != nil
	if output := options.OutputOptions; output != nil {
		for _, modality := range output.Modalities {
			switch modality {
			case provider.OutputText, provider.OutputImage, provider.OutputAudio, provider.OutputVideo:
				if !slices.Contains(state.OutputModalities, modality) {
					state.OutputModalities = append(state.OutputModalities, modality)
				}
			}
		}
	}
	if reasoning := options.ReasoningOptions; reasoning != nil {
		state.ReasoningType = reasoning.Type
		state.Effort = reasoning.Effort
	}
	for _, m := range slices.Backward(messages) {
		if m.Role != provider.MessageRoleUser && m.Role != provider.MessageRoleAssistant {
			continue
		}
		if state.Request == "" {
			for _, part := range m.Content {
				if result := part.ToolResult; result != nil {
					state.ToolResults++
					if result.Status == provider.ToolResultFailed {
						state.FailedToolResults++
					}
				}
			}
			if m.Role == provider.MessageRoleUser {
				state.Request = messageExcerpt(m, 16*1024)
			}
			continue
		}
		if text := messageExcerpt(m, 2048); text != "" {
			state.Recent = append(state.Recent, excerpt{Role: m.Role, Text: text})
			if len(state.Recent) == 4 {
				break
			}
		}
	}
	slices.Reverse(state.Recent)
	return state
}

// omission marks the text left out of an excerpt.
const omission = "\n[...]\n"

// Only include conversational text and attachment markers. Tool payloads,
// private reasoning and binary content can be large or provider-specific.
// Text over the limit keeps its beginning and its end, where a request is
// usually stated.
func messageExcerpt(m provider.Message, limit int) string {
	var parts, markers []string
	for _, part := range m.Content {
		text := part.Text
		if part.File != nil {
			media, _, _ := strings.Cut(part.File.ContentType, ";")
			media = strings.ToLower(strings.TrimSpace(media))
			switch {
			case strings.HasPrefix(media, "image/"):
				text = "[image attached]"
			case strings.HasPrefix(media, "audio/"):
				text = "[audio attached]"
			case strings.HasPrefix(media, "video/"):
				text = "[video attached]"
			case media == "application/pdf":
				text = "[PDF attached]"
			default:
				text = "[file attached]"
			}
			if !slices.Contains(markers, text) {
				markers = append(markers, text)
			}
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if len(text) <= limit {
		return text
	}

	// Reserve space for each distinct attachment type so a file between
	// long text blocks cannot disappear from the routing decision.
	budget := limit - len(omission)
	for _, marker := range markers {
		budget -= len(marker) + 1
	}
	head := budget / 2
	tail := len(text) - (budget - head)
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	gap := omission
	for _, marker := range markers {
		if !strings.Contains(text[:head], marker) && !strings.Contains(text[tail:], marker) {
			gap += marker + "\n"
		}
	}
	return text[:head] + gap + text[tail:]
}
