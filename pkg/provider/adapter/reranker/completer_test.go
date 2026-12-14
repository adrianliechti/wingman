package reranker

import (
	"context"
	"iter"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

type phasedCompleter struct{}

func (phasedCompleter) Complete(context.Context, []provider.Message, *provider.CompleteOptions) iter.Seq2[*provider.Completion, error] {
	return func(yield func(*provider.Completion, error) bool) {
		for _, message := range []provider.Message{
			{Content: []provider.Content{{MessageID: "msg_1", Phase: provider.MessagePhaseCommentary, Text: `{"rankings":[]}`}}},
			{Content: []provider.Content{{MessageID: "msg_2", Phase: provider.MessagePhaseFinalAnswer, Text: `{"rankings":[{"index":0,"score":0.9}]}`}}},
		} {
			if !yield(&provider.Completion{Message: &message}, nil) {
				return
			}
		}
	}
}

func TestRerankParsesFinalAnswerAfterJSONCommentary(t *testing.T) {
	result, err := FromCompleter("model", phasedCompleter{}).Rerank(context.Background(), "query", []string{"document"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 1 || result[0].Text != "document" || result[0].Score != 0.9 {
		t.Fatalf("rankings = %+v", result)
	}
}

func TestRerankLimits(t *testing.T) {
	for _, r := range []provider.Reranker{FromCompleter("", nil), FromEmbedder("", nil)} {
		for _, n := range []int{-1, 0} {
			got, err := r.Rerank(t.Context(), "query", []string{"doc"}, &provider.RerankOptions{Limit: &n})
			if len(got) != 0 || (err != nil) != (n < 0) {
				t.Fatalf("%T limit %d: %v, %v", r, n, got, err)
			}
		}
		if got, err := r.Rerank(t.Context(), "query", nil, nil); len(got) != 0 || err != nil {
			t.Fatalf("%T empty input: %v, %v", r, got, err)
		}
	}
	scores := []provider.Ranking{{Text: "low"}, {Text: "first", Score: 1}, {Text: "second", Score: 1}}
	if got := topRankings(scores, 2); len(got) != 2 || got[0].Text != "first" || got[1].Text != "second" {
		t.Fatalf("unstable scores: %v", got)
	}
}
