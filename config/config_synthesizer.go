package config

import (
	"errors"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/azure"
	"github.com/adrianliechti/wingman/pkg/provider/google"
	"github.com/adrianliechti/wingman/pkg/provider/mistral"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/pkg/provider/openrouter"
	"github.com/adrianliechti/wingman/pkg/provider/xai"
)

func (cfg *Config) RegisterSynthesizer(id string, p provider.Synthesizer) {
	cfg.RegisterModel(id)

	if cfg.synthesizer == nil {
		cfg.synthesizer = make(map[string]provider.Synthesizer)
	}

	if _, ok := cfg.synthesizer[""]; !ok && !cfg.isInternalModel(id) {
		cfg.synthesizer[""] = p
	}

	cfg.synthesizer[id] = p
}

func (cfg *Config) Synthesizer(id string) (provider.Synthesizer, error) {
	if cfg.synthesizer != nil {
		if s, ok := cfg.synthesizer[id]; ok {
			return s, nil
		}
	}

	return nil, errors.New("synthesizer not found: " + id)
}

func createSynthesizer(cfg providerConfig, model modelContext) (provider.Synthesizer, error) {
	switch strings.ToLower(cfg.Type) {
	case "mistral":
		return mistralSynthesizer(cfg, model)

	case "openai", "openai-compatible":
		return openaiSynthesizer(cfg, model)

	case "openrouter":
		return openrouterSynthesizer(cfg, model)

	case "azure":
		return azureSynthesizer(cfg, model)

	case "gemini", "google":
		return googleSynthesizer(cfg, model)

	case "xai":
		return xaiSynthesizer(cfg, model)

	default:
		return nil, errors.New("invalid synthesizer type: " + cfg.Type)
	}
}

func azureSynthesizer(cfg providerConfig, model modelContext) (provider.Synthesizer, error) {
	var options []azure.Option

	if voice := cfg.Vars["voice"]; voice != "" {
		options = append(options, azure.WithVoice(voice))
	}

	if cfg.Token != "" {
		options = append(options, azure.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, azure.WithClient(model.Client))
	}

	return azure.NewSynthesizer(cfg.URL, model.ID, options...)
}

func googleSynthesizer(cfg providerConfig, model modelContext) (provider.Synthesizer, error) {
	var options []google.Option

	if cfg.Token != "" {
		options = append(options, google.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, google.WithClient(model.Client))
	}

	return google.NewSynthesizer(model.ID, options...)
}

func openaiSynthesizer(cfg providerConfig, model modelContext) (provider.Synthesizer, error) {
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

	return openai.NewSynthesizer(cfg.URL, model.ID, options...)
}

func mistralSynthesizer(cfg providerConfig, model modelContext) (provider.Synthesizer, error) {
	var options []mistral.Option

	if cfg.Token != "" {
		options = append(options, mistral.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, mistral.WithClient(model.Client))
	}

	return mistral.NewSynthesizer(model.ID, options...)
}

func xaiSynthesizer(cfg providerConfig, model modelContext) (provider.Synthesizer, error) {
	var options []xai.Option

	if cfg.Token != "" {
		options = append(options, xai.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, xai.WithClient(model.Client))
	}

	return xai.NewSynthesizer(model.ID, options...)
}

func openrouterSynthesizer(cfg providerConfig, model modelContext) (provider.Synthesizer, error) {
	var options []openrouter.Option

	if cfg.Token != "" {
		options = append(options, openrouter.WithToken(cfg.Token))
	}

	if model.Client != nil {
		options = append(options, openrouter.WithClient(model.Client))
	}

	return openrouter.NewSynthesizer(model.ID, options...)
}
