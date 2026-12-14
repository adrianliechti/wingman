package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/adrianliechti/wingman/pkg/agent/assistant"
	"github.com/adrianliechti/wingman/pkg/agent/react"
	"github.com/adrianliechti/wingman/pkg/otel"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/tool"
)

func (cfg *Config) RegisterAgent(id string, p provider.Completer) {
	cfg.RegisterModel(id)

	if cfg.agents == nil {
		cfg.agents = make(map[string]provider.Completer)
	}

	cfg.agents[id] = p
}

type agentConfig struct {
	Type       string          `yaml:"type"`
	Visibility modelVisibility `yaml:"visibility"`

	Model string `yaml:"model"`

	Messages []message `yaml:"messages"`

	Tools []string `yaml:"tools"`

	Effort    string `yaml:"effort"`
	Verbosity string `yaml:"verbosity"`
}

type agentContext struct {
	Model string

	Completer provider.Completer

	Messages []provider.Message

	Tools map[string]tool.Provider

	Effort    provider.Effort
	Verbosity provider.Verbosity
}

func (cfg *Config) registerAgents(f *configFile) error {
	var configs map[string]agentConfig

	if err := decodeStrict(&f.Agents, &configs); err != nil {
		return err
	}

	routers := configIDs(&f.Routers)

	for _, id := range configIDs(&f.Agents) {

		config, ok := configs[id]

		if !ok {
			continue
		}

		if strings.TrimSpace(config.Model) == "" {
			return fmt.Errorf("agent %q: model is required", id)
		}

		if err := cfg.registerModelVisibility(id, config.Visibility); err != nil {
			return err
		}

		context := agentContext{
			Messages: make([]provider.Message, 0),

			Tools: make(map[string]tool.Provider),

			Effort:    provider.Effort(config.Effort),
			Verbosity: provider.Verbosity(config.Verbosity),
		}

		completer, err := cfg.Completer(config.Model)
		if err != nil {
			return err
		}
		context.Completer = completer

		if !slices.Contains(routers, config.Model) {
			context.Model = config.Model
		}

		for _, t := range config.Tools {
			tool, err := cfg.Tool(t)

			if err != nil {
				return err
			}

			context.Tools[t] = tool
		}

		if config.Messages != nil {
			messages, err := parseMessages(config.Messages)

			if err != nil {
				return err
			}

			context.Messages = messages
		}

		a, err := createAgent(config, context)

		if err != nil {
			return err
		}

		a = otel.NewCompleterSpan("agent "+id, a)

		cfg.RegisterAgent(id, a)
	}

	return nil
}

func createAgent(cfg agentConfig, context agentContext) (provider.Completer, error) {
	switch strings.ToLower(cfg.Type) {
	case "react":
		return reactAgent(cfg, context)

	case "assistant":
		return assistantAgent(cfg, context)

	default:
		return nil, errors.New("invalid agent type: " + cfg.Type)
	}
}

func reactAgent(cfg agentConfig, context agentContext) (provider.Completer, error) {
	var options []react.Option

	if context.Completer != nil {
		options = append(options, react.WithCompleter(context.Completer))
	}

	options = append(options, react.WithTools(slices.Collect(maps.Values(context.Tools))...))

	if context.Messages != nil {
		options = append(options, react.WithMessages(context.Messages...))
	}

	if context.Effort != "" {
		options = append(options, react.WithEffort(context.Effort))
	}

	if context.Verbosity != "" {
		options = append(options, react.WithVerbosity(context.Verbosity))
	}

	return react.New(context.Model, options...)
}

func assistantAgent(cfg agentConfig, context agentContext) (provider.Completer, error) {
	var options []assistant.Option

	if context.Completer != nil {
		options = append(options, assistant.WithCompleter(context.Completer))
	}

	if context.Messages != nil {
		options = append(options, assistant.WithMessages(context.Messages...))
	}

	if context.Effort != "" {
		options = append(options, assistant.WithEffort(context.Effort))
	}

	if context.Verbosity != "" {
		options = append(options, assistant.WithVerbosity(context.Verbosity))
	}

	return assistant.New(context.Model, options...)
}
