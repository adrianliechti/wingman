package scraper

import (
	"context"
	"errors"
)

type Provider interface {
	Scrape(ctx context.Context, url string, options *ScrapeOptions) (*Document, error)
}

var (
	ErrUnsupported = errors.New("unsupported type")
)

type ScrapeOptions struct {
	// PublicOnly restricts model-selected URLs on direct HTTP scrapers.
	PublicOnly bool
}

type Document struct {
	Text string
}
