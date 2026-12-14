package config

import (
	"errors"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/azure"
	"github.com/adrianliechti/wingman/pkg/provider/google"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/pkg/provider/openrouter"
	"github.com/adrianliechti/wingman/pkg/provider/xai"
)

func (cfg *Config) RegisterRenderer(id string, p provider.Renderer) {
	cfg.RegisterModel(id)

	if cfg.renderer == nil {
		cfg.renderer = make(map[string]provider.Renderer)
	}

	if _, ok := cfg.renderer[""]; !ok && !cfg.isInternalModel(id) {
		cfg.renderer[""] = p
	}

	cfg.renderer[id] = p
}

func (cfg *Config) Renderer(id string) (provider.Renderer, error) {
	if cfg.renderer != nil {
		if t, ok := cfg.renderer[id]; ok {
			return t, nil
		}
	}

	return nil, errors.New("renderer not found: " + id)
}

func createRenderer(cfg providerConfig, model modelContext) (provider.Renderer, error) {
	switch strings.ToLower(cfg.Type) {
	case "azure":
		return azureRenderer(cfg, model)

	case "gemini", "google":
		return googleRenderer(cfg, model)

	case "openai", "openai-compatible":
		return openaiRenderer(cfg, model)

	case "openrouter":
		return openrouterRenderer(cfg, model)

	case "xai":
		return xaiRenderer(cfg, model)

	default:
		return nil, errors.New("invalid renderer type: " + cfg.Type)
	}
}

func azureRenderer(cfg providerConfig, model modelContext) (provider.Renderer, error) {
	var options []azure.Option

	if cfg.Token != "" {
		options = append(options, azure.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, azure.WithClient(model.Client))
	}

	return azure.NewRenderer(cfg.URL, model.ID, options...)
}

func googleRenderer(cfg providerConfig, model modelContext) (provider.Renderer, error) {
	var options []google.Option

	if cfg.Token != "" {
		options = append(options, google.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, google.WithClient(model.Client))
	}

	return google.NewRenderer(model.ID, options...)
}

func openaiRenderer(cfg providerConfig, model modelContext) (provider.Renderer, error) {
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

	return openai.NewRenderer(cfg.URL, model.ID, options...)
}

func xaiRenderer(cfg providerConfig, model modelContext) (provider.Renderer, error) {
	var options []xai.Option

	if cfg.Token != "" {
		options = append(options, xai.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, xai.WithClient(model.Client))
	}

	return xai.NewRenderer(model.ID, options...)
}

func openrouterRenderer(cfg providerConfig, model modelContext) (provider.Renderer, error) {
	var options []openrouter.Option

	if cfg.Token != "" {
		options = append(options, openrouter.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, openrouter.WithClient(model.Client))
	}

	return openrouter.NewRenderer(model.ID, options...)
}
