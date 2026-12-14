package reranker

import (
	"cmp"
	"errors"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func rankingLimit(count int, options *provider.RerankOptions) (int, error) {
	if options == nil || options.Limit == nil {
		return count, nil
	}
	if *options.Limit < 0 {
		return 0, provider.InvalidRequest(errors.New("rerank limit must be non-negative"))
	}
	return min(count, *options.Limit), nil
}

func topRankings(results []provider.Ranking, limit int) []provider.Ranking {
	slices.SortStableFunc(results, func(a, b provider.Ranking) int {
		return cmp.Compare(b.Score, a.Score)
	})
	// The model may have omitted scores or returned duplicate indexes.
	return results[:min(limit, len(results))]
}
