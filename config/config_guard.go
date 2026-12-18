package config

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/adrianliechti/wingman/pkg/guard"
	"github.com/adrianliechti/wingman/pkg/guard/custom"
	"github.com/adrianliechti/wingman/pkg/guard/decision"
	"github.com/adrianliechti/wingman/pkg/guard/multi"
	"github.com/adrianliechti/wingman/pkg/guard/openai"
	"github.com/adrianliechti/wingman/pkg/otel"
)

func (cfg *Config) RegisterGuard(id string, p guard.Provider) {
	if cfg.guard == nil {
		cfg.guard = make(map[string]guard.Provider)
	}

	if _, ok := cfg.guard[""]; !ok {
		cfg.guard[""] = p
	}

	cfg.guard[id] = p
}

func (cfg *Config) Guard(id string) (guard.Provider, error) {
	if cfg.guard != nil {
		if g, ok := cfg.guard[id]; ok {
			return g, nil
		}
	}

	return nil, errors.New("guard not found: " + id)
}

type guardConfig struct {
	Type string `yaml:"type"`

	URL   string `yaml:"url"`
	Token string `yaml:"token"`

	Model string `yaml:"model"`

	Proxy *proxyConfig `yaml:"proxy"`

	Decision decision.Options `yaml:",inline"`
}

type guardContext struct {
	Client *http.Client
}

func (cfg *Config) registerGuards(f *configFile) error {
	var configs map[string]guardConfig

	if err := decodeStrict(&f.Guards, &configs); err != nil {
		return err
	}

	var guards []guard.Provider

	for _, id := range configIDs(&f.Guards) {

		config, ok := configs[id]

		if !ok {
			continue
		}

		context := guardContext{}

		if config.Proxy != nil {
			client, err := config.Proxy.proxyClient()

			if err != nil {
				return err
			}

			context.Client = client
		}

		guard, err := cfg.createGuard(config, context)

		if err != nil {
			return fmt.Errorf("guard %q: %w", id, err)
		}

		if _, ok := guard.(otel.Guard); !ok {
			guard = otel.NewGuard(config.Type, id, guard)
		}

		guards = append(guards, guard)

		cfg.RegisterGuard(id, guard)
	}

	if len(guards) > 0 {
		cfg.guard[""] = multi.New(guards...)
	}

	return nil
}

func (c *Config) createGuard(cfg guardConfig, context guardContext) (guard.Provider, error) {
	if strings.EqualFold(cfg.Type, "decision") {
		if cfg.URL != "" || cfg.Token != "" || cfg.Proxy != nil {
			return nil, errors.New("configure url, token and proxy on the decision model's provider")
		}
		_, decider, err := c.Decider(cfg.Model)
		if err != nil {
			return nil, err
		}
		return decision.New(decider, cfg.Decision)
	}
	if cfg.Decision.MaxPeople != nil || cfg.Decision.Threshold != nil || cfg.Decision.Rules != nil {
		return nil, errors.New("max_people, threshold and rules require guard type decision")
	}
	switch strings.ToLower(cfg.Type) {
	case "openai":
		return openaiGuard(cfg, context)

	case "custom":
		return customGuard(cfg, context)

	default:
		return nil, errors.New("invalid guard type: " + cfg.Type)
	}
}

func openaiGuard(cfg guardConfig, context guardContext) (guard.Provider, error) {
	var options []openai.Option

	if cfg.Token != "" {
		options = append(options, openai.WithToken(cfg.Token))
	}

	if cfg.Model != "" {
		options = append(options, openai.WithModel(cfg.Model))
	}

	if context.Client != nil {
		options = append(options, openai.WithClient(context.Client))
	}

	return openai.New(cfg.URL, options...)
}

func customGuard(cfg guardConfig, context guardContext) (guard.Provider, error) {
	var options []custom.Option

	return custom.New(cfg.URL, options...)
}
