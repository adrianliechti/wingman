package config

import (
	"context"

	"github.com/adrianliechti/wingman/pkg/policy"
	"github.com/adrianliechti/wingman/pkg/provider/tools/web"
)

// WebServices uses the same default backends and guards as the standalone
// APIs. A missing service never enables its corresponding capability.
func (cfg *Config) WebServices(ctx context.Context) web.Services {
	if cfg.Policy == nil || cfg.Policy.Verify(ctx, policy.ResourceModel, "", policy.ActionAccess) != nil {
		return web.Services{}
	}
	search, _ := cfg.Searcher("")
	fetch, _ := cfg.Scraper("")
	research, _ := cfg.Researcher("")
	return web.Services{Searcher: search, Scraper: fetch, Researcher: research}
}
