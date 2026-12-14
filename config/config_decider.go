package config

import (
	"context"
	"errors"
	"strings"

	"github.com/adrianliechti/wingman/pkg/policy"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/google"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/pkg/provider/typesafe"
)

func (cfg *Config) RegisterDecider(id string, p provider.Decider) {
	cfg.RegisterModel(id)
	cfg.decider.register(id, p, !cfg.isInternalModel(id))
}

// Decider returns the configured model alias as well as its provider so
// callers can apply access policies to the actual selection.
func (cfg *Config) Decider(id string) (string, provider.Decider, error) {
	if model, p, ok := cfg.decider.lookup(id); ok {
		return model, p, nil
	}
	if id == "" {
		return "", nil, errors.New("no decision model configured")
	}
	return "", nil, errors.New("decision model not found: " + id)
}

// ToolDecider selects the ordinary default decision model only when the
// request can use it. A caller without access still gets local discovery.
func (cfg *Config) ToolDecider(ctx context.Context, tools []provider.Tool) provider.Decider {
	for _, t := range tools {
		if t.Kind != provider.ToolKindToolSearch || t.Execution == "client" || t.Name == "tool_search_tool_regex" {
			continue
		}
		id, d, err := cfg.Decider("")
		if err == nil && cfg.Policy.Verify(ctx, policy.ResourceModel, id, policy.ActionAccess) == nil {
			return d
		}
		break
	}
	return nil
}

func createDecider(cfg providerConfig, model modelContext) (provider.Decider, error) {
	if strings.EqualFold(cfg.Type, "gemini") || strings.EqualFold(cfg.Type, "google") {
		var options []google.Option
		if cfg.Token != "" {
			options = append(options, google.WithToken(cfg.Token))
		}
		if model.Client != nil {
			options = append(options, google.WithClient(model.Client))
		}
		if model.MaxRetries != nil {
			options = append(options, google.WithMaxRetries(*model.MaxRetries))
		}
		return google.NewDecider(cfg.URL, model.ID, options...)
	}
	if strings.EqualFold(cfg.Type, "openai") || strings.EqualFold(cfg.Type, "openai-compatible") {
		var options []openai.Option
		if cfg.Token != "" {
			options = append(options, openai.WithToken(cfg.Token))
		}
		if model.Client != nil {
			options = append(options, openai.WithClient(model.Client))
		}
		if model.MaxRetries != nil {
			options = append(options, openai.WithMaxRetries(*model.MaxRetries))
		}
		return openai.NewDecider(cfg.URL, model.ID, options...)
	}
	if !strings.EqualFold(cfg.Type, "typesafe") {
		return nil, errors.New("invalid decider type: " + cfg.Type)
	}
	var options []typesafe.Option
	if cfg.Token != "" {
		options = append(options, typesafe.WithToken(cfg.Token))
	}
	if model.Client != nil {
		options = append(options, typesafe.WithClient(model.Client))
	}
	if model.MaxRetries != nil {
		options = append(options, typesafe.WithMaxRetries(*model.MaxRetries))
	}
	return typesafe.NewDecider(cfg.URL, model.ID, options...)
}
