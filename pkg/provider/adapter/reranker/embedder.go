package reranker

import (
	"context"
	"errors"

	"github.com/adrianliechti/wingman/pkg/provider"
)

var _ provider.Reranker = (*EmbedderAdapter)(nil)

type EmbedderAdapter struct {
	model string

	embedder provider.Embedder
}

func FromEmbedder(model string, embedder provider.Embedder) *EmbedderAdapter {
	return &EmbedderAdapter{
		model: model,

		embedder: embedder,
	}
}

func (a *EmbedderAdapter) Rerank(ctx context.Context, query string, texts []string, options *provider.RerankOptions) ([]provider.Ranking, error) {
	limit, err := rankingLimit(len(texts), options)
	if err != nil || limit == 0 {
		return nil, err
	}

	queryResult, err := a.embedder.Embed(ctx, []string{query}, nil)

	if err != nil {
		return nil, err
	}

	if len(queryResult.Embeddings) == 0 {
		return nil, errors.New("no embedding returned for query")
	}

	textsResult, err := a.embedder.Embed(ctx, texts, nil)

	if err != nil {
		return nil, err
	}

	if len(textsResult.Embeddings) != len(texts) {
		return nil, errors.New("embedding count does not match text count")
	}

	var results []provider.Ranking

	for i, text := range texts {
		score := provider.CosineSimilarity(queryResult.Embeddings[0], textsResult.Embeddings[i])

		results = append(results, provider.Ranking{
			Text:  text,
			Score: float64(score),
		})
	}

	return topRankings(results, limit), nil
}
