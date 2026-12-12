package router

import (
	"context"
	"errors"
	"iter"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// mockCompleter is a configurable mock for testing
type mockCompleter struct {
	delay    time.Duration
	err      error
	response string
	calls    atomic.Int64
}

func (m *mockCompleter) Complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		m.calls.Add(1)

		if m.delay > 0 {
			select {
			case <-time.After(m.delay):
			case <-ctx.Done():
				yield(nil, ctx.Err())
				return
			}
		}

		if m.err != nil {
			yield(nil, m.err)
			return
		}

		yield(&provider.Completion{
			ID: "test",
			Message: &provider.Message{
				Role: provider.MessageRoleAssistant,
				Content: []provider.Content{
					{Text: m.response},
				},
			},
		}, nil)
	}
}

// firstCandidate is a deterministic strategy that always picks the lowest index
func firstCandidate(candidates []int, _ []*ProviderStats) int {
	return candidates[0]
}

func collect(t *testing.T, c *Completer, ctx context.Context) (*provider.Completion, error) {
	t.Helper()

	messages := []provider.Message{provider.UserMessage("test")}

	var result *provider.Completion
	var lastErr error

	for completion, err := range c.Complete(ctx, messages, nil) {
		if err != nil {
			lastErr = err
			continue
		}

		result = completion
	}

	return result, lastErr
}

func TestNewCompleter(t *testing.T) {
	t.Run("requires at least one completer", func(t *testing.T) {
		_, err := NewCompleter(nil, firstCandidate)
		if err == nil {
			t.Error("expected error for empty completers")
		}
	})
}

func TestComplete(t *testing.T) {
	t.Run("routes to available provider", func(t *testing.T) {
		mock := &mockCompleter{response: "hello"}
		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate)

		result, err := collect(t, c, context.Background())

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result == nil || result.Message.Text() != "hello" {
			t.Errorf("expected 'hello', got %v", result)
		}
	})

	t.Run("fails over to next provider before first token", func(t *testing.T) {
		failing := &mockCompleter{err: errors.New("provider error")}
		healthy := &mockCompleter{response: "ok"}

		c, _ := NewCompleter([]provider.Completer{failing, healthy}, firstCandidate)

		result, err := collect(t, c, context.Background())

		if err != nil {
			t.Fatalf("expected failover to hide the error, got: %v", err)
		}

		if result == nil || result.Message.Text() != "ok" {
			t.Errorf("expected 'ok' from healthy provider, got %v", result)
		}

		if failing.calls.Load() != 1 || healthy.calls.Load() != 1 {
			t.Errorf("expected both providers tried once, got %d and %d", failing.calls.Load(), healthy.calls.Load())
		}
	})

	t.Run("yields last error when all providers fail", func(t *testing.T) {
		mock := &mockCompleter{err: errors.New("provider error")}
		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate)

		result, err := collect(t, c, context.Background())

		if result != nil {
			t.Errorf("expected no result, got %v", result)
		}

		if err == nil || err.Error() != "provider error" {
			t.Errorf("expected provider error, got %v", err)
		}
	})

	t.Run("opens circuit after threshold failures", func(t *testing.T) {
		mock := &mockCompleter{err: errors.New("provider error")}
		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate)

		ctx := context.Background()

		for range DefaultFailureThreshold {
			collect(t, c, ctx)
		}

		if state := c.stats[0].Metrics().State; state != CircuitOpen {
			t.Errorf("expected circuit open after %d failures, got %v", DefaultFailureThreshold, state)
		}
	})

	t.Run("uses fallback when all providers unavailable", func(t *testing.T) {
		failing := &mockCompleter{err: errors.New("provider error")}
		fallback := &mockCompleter{response: "fallback"}

		c, _ := NewCompleter([]provider.Completer{failing}, firstCandidate,
			WithFallback(fallback),
			WithRecoveryTimeout(time.Hour),
		)

		ctx := context.Background()

		for range DefaultFailureThreshold {
			collect(t, c, ctx)
		}

		result, err := collect(t, c, ctx)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result == nil || result.Message.Text() != "fallback" {
			t.Errorf("expected 'fallback', got %v", result)
		}

		if failing.calls.Load() != DefaultFailureThreshold {
			t.Errorf("open circuit should not receive calls, got %d", failing.calls.Load())
		}
	})
}

func TestFirstTokenTimeout(t *testing.T) {
	t.Run("fails over when first token times out", func(t *testing.T) {
		slow := &mockCompleter{response: "slow", delay: time.Second}
		fast := &mockCompleter{response: "fast"}

		c, _ := NewCompleter([]provider.Completer{slow, fast}, firstCandidate,
			WithFirstTokenTimeout(20*time.Millisecond),
		)

		start := time.Now()
		result, err := collect(t, c, context.Background())

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result == nil || result.Message.Text() != "fast" {
			t.Errorf("expected 'fast' after timeout failover, got %v", result)
		}

		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("failover took too long: %v", elapsed)
		}

		if rate := c.stats[0].Metrics().ErrorRate; rate <= 0 {
			t.Error("expected timeout to count as failure for the slow provider")
		}
	})

	t.Run("does not interrupt delivery after first token", func(t *testing.T) {
		mock := &mockCompleter{response: "ok", delay: 10 * time.Millisecond}

		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate,
			WithFirstTokenTimeout(time.Minute),
		)

		result, err := collect(t, c, context.Background())

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result == nil || result.Message.Text() != "ok" {
			t.Errorf("expected 'ok', got %v", result)
		}
	})
}

func TestCancellation(t *testing.T) {
	t.Run("caller cancellation is not a provider failure", func(t *testing.T) {
		mock := &mockCompleter{response: "ok", delay: time.Second}
		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate)

		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(10*time.Millisecond, cancel)

		_, err := collect(t, c, ctx)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		metrics := c.stats[0].Metrics()

		if metrics.ErrorRate != 0 {
			t.Errorf("cancellation must not count as failure, got error rate %v", metrics.ErrorRate)
		}

		if metrics.State != CircuitClosed {
			t.Errorf("expected circuit closed, got %v", metrics.State)
		}

		if inflight := c.stats[0].Metrics().Inflight; inflight != 0 {
			t.Errorf("expected 0 inflight after cancel, got %d", inflight)
		}
	})
}

func TestCircuitRecovery(t *testing.T) {
	t.Run("recovers circuit after timeout", func(t *testing.T) {
		mock := &mockCompleter{err: errors.New("provider error")}

		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate,
			WithRecoveryTimeout(10*time.Millisecond),
		)

		ctx := context.Background()

		for range DefaultFailureThreshold {
			collect(t, c, ctx)
		}

		if state := c.stats[0].Metrics().State; state != CircuitOpen {
			t.Fatal("expected circuit to be open")
		}

		time.Sleep(20 * time.Millisecond)

		mock.err = nil
		mock.response = "recovered"

		result, err := collect(t, c, ctx)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result == nil || result.Message.Text() != "recovered" {
			t.Errorf("expected 'recovered', got %v", result)
		}

		if state := c.stats[0].Metrics().State; state != CircuitClosed {
			t.Errorf("expected circuit closed after recovery, got %v", state)
		}
	})

	t.Run("retry-after extends the recovery wait", func(t *testing.T) {
		mock := &mockCompleter{err: &provider.ProviderError{Kind: provider.ErrorKindRateLimited, Message: "rate limited", RetryAfter: time.Hour}}

		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate,
			WithRecoveryTimeout(10*time.Millisecond),
		)

		ctx := context.Background()

		for range DefaultFailureThreshold {
			collect(t, c, ctx)
		}

		if state := c.stats[0].Metrics().State; state != CircuitOpen {
			t.Fatal("expected circuit to be open")
		}

		time.Sleep(20 * time.Millisecond)

		mock.calls.Store(0)
		collect(t, c, ctx)

		if calls := mock.calls.Load(); calls != 0 {
			t.Errorf("expected no probe before retry-after elapses, got %d calls", calls)
		}
	})

	t.Run("allows a single half-open probe", func(t *testing.T) {
		mock := &mockCompleter{err: errors.New("provider error")}

		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate,
			WithRecoveryTimeout(10*time.Millisecond),
		)

		ctx := context.Background()

		for range DefaultFailureThreshold {
			collect(t, c, ctx)
		}

		time.Sleep(20 * time.Millisecond)

		mock.err = nil
		mock.response = "ok"
		mock.delay = 50 * time.Millisecond
		mock.calls.Store(0)

		var wg sync.WaitGroup

		wg.Go(func() {
			collect(t, c, ctx)
		})

		time.Sleep(10 * time.Millisecond)

		// While the probe is inflight, no other request may reach the provider
		_, err := collect(t, c, ctx)

		if err == nil {
			t.Error("expected error while probe is inflight")
		}

		wg.Wait()

		if calls := mock.calls.Load(); calls != 1 {
			t.Errorf("expected a single probe request, got %d", calls)
		}
	})
}

func TestInflightTracking(t *testing.T) {
	t.Run("tracks inflight requests correctly", func(t *testing.T) {
		mock := &mockCompleter{response: "ok", delay: 50 * time.Millisecond}
		c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate)

		var wg sync.WaitGroup

		wg.Go(func() {
			collect(t, c, context.Background())
		})

		time.Sleep(10 * time.Millisecond)

		if inflight := c.stats[0].Metrics().Inflight; inflight != 1 {
			t.Errorf("expected 1 inflight request, got %d", inflight)
		}

		wg.Wait()

		if inflight := c.stats[0].Metrics().Inflight; inflight != 0 {
			t.Errorf("expected 0 inflight requests after completion, got %d", inflight)
		}
	})
}

// completerFunc allows ad-hoc completer behaviors in tests
type completerFunc func(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions) iter.Seq2[*provider.Completion, error]

func (f completerFunc) Complete(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return f(ctx, messages, options)
}

func TestClientErrors(t *testing.T) {
	t.Run("4xx errors do not fail over or count as provider failure", func(t *testing.T) {
		badRequest := &provider.ProviderError{Kind: provider.ErrorKindInvalidArgument, Message: "invalid request"}

		failing := &mockCompleter{err: badRequest}
		healthy := &mockCompleter{response: "ok"}

		c, _ := NewCompleter([]provider.Completer{failing, healthy}, firstCandidate)

		result, err := collect(t, c, context.Background())

		if result != nil {
			t.Errorf("expected no result, got %v", result)
		}

		if !errors.Is(err, badRequest) {
			t.Errorf("expected the 400 error surfaced directly, got %v", err)
		}

		if healthy.calls.Load() != 0 {
			t.Error("client error must not fail over to the next provider")
		}

		metrics := c.stats[0].Metrics()

		if metrics.ErrorRate != 0 || metrics.Inflight != 0 {
			t.Errorf("client error must not count against provider health, got rate %v inflight %d", metrics.ErrorRate, metrics.Inflight)
		}
	})

	t.Run("401 fails over and counts as provider failure", func(t *testing.T) {
		unauthorized := &mockCompleter{err: &provider.ProviderError{Kind: provider.ErrorKindUnauthenticated, Message: "invalid api key"}}
		healthy := &mockCompleter{response: "ok"}

		c, _ := NewCompleter([]provider.Completer{unauthorized, healthy}, firstCandidate)

		result, err := collect(t, c, context.Background())

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result == nil || result.Message.Text() != "ok" {
			t.Errorf("expected failover to healthy provider, got %v", result)
		}

		if rate := c.stats[0].Metrics().ErrorRate; rate <= 0 {
			t.Error("expected auth error to count as provider failure")
		}
	})

	// The kind classifies errors that arrive without a status, such as a
	// request error inside a stream, and quotas, which are per provider.
	for _, tc := range []struct {
		name     string
		err      *provider.ProviderError
		failover bool
	}{
		{"streamed request error", &provider.ProviderError{Kind: provider.ErrorKindInvalidArgument, Message: "invalid schema"}, false},
		{"streamed upstream failure", &provider.ProviderError{Kind: provider.ErrorKindInternal, Message: "server error"}, true},
		{"billing", &provider.ProviderError{Kind: provider.ErrorKindForStatus(402), Message: "credit balance too low"}, true},
		{"quota", &provider.ProviderError{Kind: provider.ErrorKindQuotaExceeded, Message: "quota exceeded"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failing := &mockCompleter{err: tc.err}
			healthy := &mockCompleter{response: "ok"}
			c, _ := NewCompleter([]provider.Completer{failing, healthy}, firstCandidate)
			result, err := collect(t, c, context.Background())
			if failedOver := healthy.calls.Load() != 0; failedOver != tc.failover {
				t.Fatalf("failed over = %t, want %t (result %v, error %v)", failedOver, tc.failover, result, err)
			}
			if tc.failover && (err != nil || result == nil || result.Message.Text() != "ok") {
				t.Fatalf("expected the healthy provider's answer, got %v, %v", result, err)
			}
			if !tc.failover && !errors.Is(err, tc.err) {
				t.Fatalf("expected the request error surfaced directly, got %v", err)
			}
		})
	}

	t.Run("429 still fails over", func(t *testing.T) {
		limited := &mockCompleter{err: &provider.ProviderError{Kind: provider.ErrorKindRateLimited, Message: "rate limited"}}
		healthy := &mockCompleter{response: "ok"}

		c, _ := NewCompleter([]provider.Completer{limited, healthy}, firstCandidate)

		result, err := collect(t, c, context.Background())

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result == nil || result.Message.Text() != "ok" {
			t.Errorf("expected failover to healthy provider, got %v", result)
		}

		if rate := c.stats[0].Metrics().ErrorRate; rate <= 0 {
			t.Error("expected rate limit to count as provider failure")
		}
	})
}

func TestMidStreamFailure(t *testing.T) {
	t.Run("stream ending in error counts as provider failure", func(t *testing.T) {
		broken := completerFunc(func(ctx context.Context, messages []provider.Message, options *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
			return func(yield func(*provider.Completion, error) bool) {
				completion := &provider.Completion{
					ID: "test",
					Message: &provider.Message{
						Role:    provider.MessageRoleAssistant,
						Content: []provider.Content{{Text: "partial"}},
					},
				}

				if !yield(completion, nil) {
					return
				}

				yield(nil, errors.New("stream interrupted"))
			}
		})

		c, _ := NewCompleter([]provider.Completer{broken}, firstCandidate)

		result, err := collect(t, c, context.Background())

		if result == nil || result.Message.Text() != "partial" {
			t.Errorf("expected partial output delivered, got %v", result)
		}

		if err == nil {
			t.Error("expected the mid-stream error passed to the caller")
		}

		if rate := c.stats[0].Metrics().ErrorRate; rate <= 0 {
			t.Error("expected interrupted stream to count as provider failure")
		}
	})
}

func TestStreamCommitBoundary(t *testing.T) {
	broken := errors.New("upstream stream ended")
	for _, tc := range []struct {
		name      string
		stop      provider.Completion
		committed bool
	}{
		{"empty text item", provider.Completion{Message: &provider.Message{Content: []provider.Content{{TextPresent: true}}}}, false},
		{"empty reasoning item", provider.Completion{Message: &provider.Message{Content: []provider.Content{{Reasoning: &provider.Reasoning{ID: "item"}}}}}, false},
		{"signed reasoning", provider.Completion{Message: &provider.Message{Content: []provider.Content{{Reasoning: &provider.Reasoning{Signature: "sig"}}}}}, true},
		{"tool call", provider.Completion{Message: &provider.Message{Content: []provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "call"})}}}, true},
		{"refusal", provider.Completion{StopReason: provider.StopReasonRefusal}, true},
		{"incomplete", provider.Completion{Status: provider.CompletionStatusIncomplete}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := completerFunc(func(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
				return func(yield func(*provider.Completion, error) bool) {
					if yield(&provider.Completion{ID: "prelude"}, nil) && yield(&tc.stop, nil) {
						yield(nil, broken)
					}
				}
			})
			next := &mockCompleter{response: "backup"}
			c, err := NewCompleter([]provider.Completer{first, next}, firstCandidate)
			if err != nil {
				t.Fatal(err)
			}
			var chunks int
			var streamErr error
			for chunk, err := range c.Complete(t.Context(), nil, nil) {
				if err != nil {
					streamErr = err
					continue
				}
				chunks++
				if !tc.committed && chunk.Message.Text() != "backup" {
					t.Fatal("leaked a failed stream prelude")
				}
			}
			if tc.committed {
				if !errors.Is(streamErr, broken) || chunks != 2 || next.calls.Load() != 0 {
					t.Fatalf("committed stream: %d chunks, %v", chunks, streamErr)
				}
			} else if streamErr != nil || chunks != 1 || next.calls.Load() != 1 {
				t.Fatalf("failed over stream: %d chunks, %v", chunks, streamErr)
			}
		})
	}
}

func TestPreludeDoesNotStopDeadline(t *testing.T) {
	stalled := completerFunc(func(ctx context.Context, _ []provider.Message, _ *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			if yield(&provider.Completion{ID: "metadata"}, nil) {
				<-ctx.Done()
			}
		}
	})
	next := &mockCompleter{response: "backup"}
	c, err := NewCompleter([]provider.Completer{stalled, next}, firstCandidate, WithFirstTokenTimeout(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result, err := collect(t, c, ctx)
	if err != nil || result.Message.Text() != "backup" || next.calls.Load() != 1 {
		t.Fatalf("prelude stalled failover: %v %v", result, err)
	}
}

func assistantChunk(content provider.Content) *provider.Completion {
	return &provider.Completion{ID: "test", Message: &provider.Message{Role: provider.MessageRoleAssistant, Content: []provider.Content{content}}}
}

func TestSilentReasoningMeetsDeadline(t *testing.T) {
	thinker := completerFunc(func(ctx context.Context, _ []provider.Message, _ *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			if !yield(&provider.Completion{ID: "test"}, nil) || !yield(assistantChunk(provider.ReasoningContent(provider.Reasoning{ID: "item"})), nil) {
				return
			}
			select {
			case <-time.After(100 * time.Millisecond):
				yield(assistantChunk(provider.Content{Text: "thought through"}), nil)
			case <-ctx.Done():
				yield(nil, ctx.Err())
			}
		}
	})
	next := &mockCompleter{response: "backup"}
	c, _ := NewCompleter([]provider.Completer{thinker, next}, firstCandidate, WithFirstTokenTimeout(20*time.Millisecond))

	result, err := collect(t, c, t.Context())
	if err != nil || result.Message.Text() != "thought through" || next.calls.Load() != 0 {
		t.Fatalf("reasoning member lost the request: %v %v", result, err)
	}
	if ttft := c.stats[0].Metrics().TTFT; ttft >= 100*time.Millisecond {
		t.Errorf("time to first token includes the reasoning: %v", ttft)
	}
}

func TestBufferedResponseMeetsDeadline(t *testing.T) {
	buffered := completerFunc(func(ctx context.Context, _ []provider.Message, _ *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			provider.NotifyPending(ctx)
			select {
			case <-time.After(80 * time.Millisecond):
				yield(assistantChunk(provider.TextContent("valid")), nil)
			case <-ctx.Done():
				yield(nil, ctx.Err())
			}
		}
	})
	backup := &mockCompleter{response: "backup"}
	c, _ := NewCompleter([]provider.Completer{buffered, backup}, firstCandidate, WithFirstTokenTimeout(20*time.Millisecond))
	result, err := collect(t, c, t.Context())
	if err != nil || result.Message.Text() != "valid" || backup.calls.Load() != 0 {
		t.Fatalf("buffering triggered failover: %v %v", result, err)
	}
}

func TestFailedStatusAfterOutput(t *testing.T) {
	first := completerFunc(func(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			if yield(assistantChunk(provider.TextContent("partial")), nil) {
				yield(&provider.Completion{Status: provider.CompletionStatusFailed}, nil)
			}
		}
	})
	backup := &mockCompleter{response: "backup"}
	c, _ := NewCompleter([]provider.Completer{first, backup}, firstCandidate)
	result, err := collect(t, c, t.Context())
	if provider.KindFromError(err) != provider.ErrorKindInternal || result.Message.Text() != "partial" || backup.calls.Load() != 0 || c.stats[0].Metrics().ErrorRate <= 0 {
		t.Fatalf("wrong failure after commit: %v %v", result, err)
	}
}

func TestEmptyAnswerIsDelivered(t *testing.T) {
	empty := completerFunc(func(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(yield func(*provider.Completion, error) bool) {
			if yield(&provider.Completion{ID: "test"}, nil) {
				yield(&provider.Completion{ID: "test", StopReason: provider.StopReasonEndTurn, Message: &provider.Message{Role: provider.MessageRoleAssistant}}, nil)
			}
		}
	})
	next := &mockCompleter{response: "backup"}
	fallback := &mockCompleter{response: "fallback"}
	c, _ := NewCompleter([]provider.Completer{empty, next}, firstCandidate, WithFallback(fallback))

	var chunks []*provider.Completion
	for chunk, err := range c.Complete(t.Context(), nil, nil) {
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, chunk)
	}
	if len(chunks) != 2 || chunks[1].StopReason != provider.StopReasonEndTurn || next.calls.Load()+fallback.calls.Load() != 0 {
		t.Fatalf("empty answer was replaced: %d chunks, %d other calls", len(chunks), next.calls.Load()+fallback.calls.Load())
	}
	if rate := c.stats[0].Metrics().ErrorRate; rate != 0 {
		t.Errorf("empty answer counted as a failure: %v", rate)
	}

	silent := completerFunc(func(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
		return func(func(*provider.Completion, error) bool) {}
	})
	c, _ = NewCompleter([]provider.Completer{silent, next}, firstCandidate)
	if result, err := collect(t, c, t.Context()); err != nil || result.Message.Text() != "backup" {
		t.Fatalf("a member without any response kept the request: %v %v", result, err)
	}
}

func TestDistinctMembersTryNextAfterRejection(t *testing.T) {
	tooLong := &provider.ProviderError{Kind: provider.ErrorKindInvalidArgument, Message: "prompt is too long"}
	unsupported := &provider.ProviderError{Kind: provider.ErrorKindUnprocessable, Message: "images are not supported"}

	small := &mockCompleter{err: tooLong}
	large := &mockCompleter{response: "ok"}
	c, _ := NewCompleter([]provider.Completer{small, large}, firstCandidate, WithDistinctMembers())
	result, err := collect(t, c, t.Context())
	if err != nil || result.Message.Text() != "ok" {
		t.Fatalf("rejected request was not tried on the other member: %v %v", result, err)
	}
	if metrics := c.stats[0].Metrics(); metrics.ErrorRate != 0 || metrics.Inflight != 0 {
		t.Errorf("rejection counted against the member: %+v", metrics)
	}

	c, _ = NewCompleter([]provider.Completer{small, &mockCompleter{err: unsupported}}, firstCandidate, WithDistinctMembers())
	if _, err := collect(t, c, t.Context()); !errors.Is(err, tooLong) {
		t.Errorf("want the first rejection, got %v", err)
	}

	down := &mockCompleter{err: &provider.ProviderError{Kind: provider.ErrorKindUnavailable, Message: "overloaded"}}
	c, _ = NewCompleter([]provider.Completer{small, down}, firstCandidate, WithDistinctMembers())
	if _, err := collect(t, c, t.Context()); provider.CodeFromError(err, 0) != 503 {
		t.Errorf("want the failure that may pass, got %v", err)
	}

	denied := &mockCompleter{err: &provider.ProviderError{Kind: provider.ErrorKindQuotaExceeded, Message: "budget exhausted", Err: provider.ErrRejected}}
	other := &mockCompleter{response: "ok"}
	c, _ = NewCompleter([]provider.Completer{denied, other}, firstCandidate, WithDistinctMembers())
	if _, err := collect(t, c, t.Context()); !errors.Is(err, provider.ErrRejected) || other.calls.Load() != 0 {
		t.Errorf("a rejection that holds for every member moved on: %v", err)
	}
}

func TestFallbackHasNoFirstTokenDeadline(t *testing.T) {
	failing := &mockCompleter{err: errors.New("provider error")}
	fallback := &mockCompleter{response: "fallback", delay: 100 * time.Millisecond}
	c, _ := NewCompleter([]provider.Completer{failing}, firstCandidate, WithFallback(fallback), WithFirstTokenTimeout(20*time.Millisecond))

	result, err := collect(t, c, t.Context())
	if err != nil || result.Message.Text() != "fallback" {
		t.Fatalf("slow fallback was cut off: %v %v", result, err)
	}
}

func TestNestedRouterOwnsFirstTokenDeadline(t *testing.T) {
	stalled := &mockCompleter{response: "stalled", delay: time.Minute}
	healthy := &mockCompleter{response: "healthy"}
	pool, _ := NewCompleter([]provider.Completer{stalled, healthy}, firstCandidate, WithFirstTokenTimeout(30*time.Millisecond))
	other := &mockCompleter{response: "other"}
	c, _ := NewCompleter([]provider.Completer{pool, other}, firstCandidate, WithFirstTokenTimeout(30*time.Millisecond))

	result, err := collect(t, c, t.Context())
	if err != nil || result.Message.Text() != "healthy" || other.calls.Load() != 0 {
		t.Fatalf("pool did not fail over on its own: %v %v", result, err)
	}
	if rate := pool.stats[0].Metrics().ErrorRate; rate <= 0 {
		t.Error("stalled member was not recorded as failed")
	}
	if rate := c.stats[0].Metrics().ErrorRate; rate != 0 {
		t.Errorf("pool was recorded as failed: %v", rate)
	}

	// With nothing left in the pool, the outer deadline applies again.
	hung := &mockCompleter{response: "hung", delay: time.Minute}
	pool, _ = NewCompleter([]provider.Completer{&mockCompleter{err: errors.New("provider error")}}, firstCandidate, WithFallback(hung), WithFirstTokenTimeout(30*time.Millisecond))
	c, _ = NewCompleter([]provider.Completer{pool, other}, firstCandidate, WithFirstTokenTimeout(30*time.Millisecond))
	if result, err := collect(t, c, t.Context()); err != nil || result.Message.Text() != "other" {
		t.Fatalf("hung fallback of a nested pool kept the request: %v %v", result, err)
	}
}

func TestDeliveredStreamIgnoresLateCancellation(t *testing.T) {
	mock := &mockCompleter{response: "complete"}
	c, _ := NewCompleter([]provider.Completer{mock}, firstCandidate, WithFailureThreshold(1), WithRecoveryTimeout(time.Millisecond))

	// Open the circuit, so the next request is the probe that must close it.
	mock.err = errors.New("provider error")
	collect(t, c, t.Context())
	mock.err = nil
	time.Sleep(5 * time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for chunk, err := range c.Complete(ctx, nil, nil) {
		if err != nil {
			t.Fatalf("complete stream reported %v", err)
		}
		if chunk.Message.Text() == "complete" {
			cancel()
		}
	}
	if state := c.stats[0].Metrics().State; state != CircuitClosed {
		t.Errorf("delivered probe left the circuit in state %v", state)
	}
}
