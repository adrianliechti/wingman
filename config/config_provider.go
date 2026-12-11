package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/adrianliechti/wingman/pkg/budget"
	"github.com/adrianliechti/wingman/pkg/otel"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/adapter/reranker"
	"github.com/adrianliechti/wingman/pkg/provider/adapter/signatures"

	"go.yaml.in/yaml/v4"
)

func (cfg *Config) registerProviders(f *configFile) error {
	var firstReranker provider.Reranker
	var explicitDefault string

	for _, p := range f.Providers {
		models := map[string]modelConfig{}

		node := &p.Models
		for node.Kind == yaml.AliasNode {
			node = node.Alias
		}
		var ids []string
		if node.Kind == yaml.SequenceNode {
			if err := node.Decode(&ids); err != nil {
				return err
			}

			for _, id := range ids {
				models[id] = modelConfig{
					ID: id,
				}
			}
		} else {
			if err := decodeStrict(node, &models); err != nil {
				return err
			}
			ids = configIDs(node)
		}

		for _, id := range ids {

			if id == "" {
				continue
			}

			m, ok := models[id]

			if !ok {
				continue
			}

			if err := cfg.registerModelVisibility(id, m.Visibility); err != nil {
				return err
			}

			if m.ID == "" {
				m.ID = id
			}

			types := []ModelType(m.Type)

			if len(types) == 0 && strings.EqualFold(p.Type, "typesafe") {
				types = []ModelType{ModelTypeDecider}
			}

			if len(types) == 0 {
				types = detectModelTypes(p.Type, m.ID)
			}

			if len(types) == 0 {
				types = detectModelTypes(p.Type, id)
			}

			if len(types) == 0 {
				return errors.New("invalid model type: " + id)
			}

			if m.Default {
				switch {
				case !slices.Contains(types, ModelTypeCompleter):
					return fmt.Errorf("model %q: default requires a completion model", id)
				case cfg.isInternalModel(id):
					return fmt.Errorf("model %q: default requires public or hidden visibility", id)
				case explicitDefault != "" && explicitDefault != id:
					return fmt.Errorf("models %q and %q both set default: true", explicitDefault, id)
				}
				explicitDefault = id
			}

			maxRetries := m.MaxRetries

			if maxRetries == nil {
				maxRetries = p.MaxRetries
			}

			context := modelContext{
				ID: m.ID,

				Name:        m.Name,
				Description: m.Description,

				MaxRetries: maxRetries,
			}

			if p.Proxy != nil {
				client, err := p.Proxy.proxyClient()

				if err != nil {
					return err
				}

				context.Client = client
			}

			for _, modelType := range types {
				switch modelType {
				case ModelTypeDecider:
					decider, err := createDecider(p, context)
					if err != nil {
						return err
					}
					if cfg.Budget != nil {
						decider = budget.NewDecider(p.Type, m.ID, decider, cfg.Budget)
					}
					if _, ok := decider.(otel.Decider); !ok {
						decider = otel.NewDecider(p.Type, m.ID, decider)
					}
					cfg.RegisterDecider(id, decider)

				case ModelTypeCompleter:
					completer, err := createCompleter(p, context)

					if err != nil {
						return err
					}

					if cfg.Budget != nil {
						completer = budget.NewCompleter(p.Type, m.ID, completer, cfg.Budget)
					}

					if p.ReasoningSignatures != nil && !*p.ReasoningSignatures {
						completer = signatures.FromCompleter(completer)
					} else {
						// signatures only replay into the model that produced them
						completer = signatures.ScopedTo(id, completer)
					}

					if _, ok := completer.(otel.Completer); !ok {
						completer = otel.NewCompleter(p.Type, m.ID, completer)
					}

					cfg.RegisterCompleter(id, completer)
					cfg.RegisterReranker(id, reranker.FromCompleter(id, completer))

				case ModelTypeEmbedder:
					embedder, err := createEmbedder(p, context)

					if err != nil {
						return err
					}

					if cfg.Budget != nil {
						embedder = budget.NewEmbedder(p.Type, m.ID, embedder, cfg.Budget)
					}

					if _, ok := embedder.(otel.Embedder); !ok {
						embedder = otel.NewEmbedder(p.Type, m.ID, embedder)
					}

					cfg.RegisterEmbedder(id, embedder)
					cfg.RegisterReranker(id, reranker.FromEmbedder(id, embedder))

				case ModelTypeReranker:
					reranker, err := createReranker(p, context)

					if err != nil {
						return err
					}

					if cfg.Budget != nil {
						reranker = budget.NewReranker(p.Type, m.ID, reranker, cfg.Budget)
					}
					if _, ok := reranker.(otel.Reranker); !ok {
						reranker = otel.NewReranker(p.Type, m.ID, reranker)
					}

					cfg.RegisterReranker(id, reranker)

					if firstReranker == nil && !cfg.isInternalModel(id) {
						firstReranker = reranker
					}

				case ModelTypeRealtime:
					realtime, err := createRealtime(p, context)

					if err != nil {
						return err
					}

					if cfg.Budget != nil {
						realtime = budget.NewRealtime(p.Type, m.ID, realtime, cfg.Budget)
					}
					cfg.RegisterRealtime(id, realtime)

				case ModelTypeRenderer:
					renderer, err := createRenderer(p, context)

					if err != nil {
						return err
					}

					if cfg.Budget != nil {
						renderer = budget.NewRenderer(p.Type, m.ID, renderer, cfg.Budget)
					}
					if _, ok := renderer.(otel.Renderer); !ok {
						renderer = otel.NewRenderer(p.Type, m.ID, renderer)
					}

					cfg.RegisterRenderer(id, renderer)

				case ModelTypeSynthesizer:
					synthesizer, err := createSynthesizer(p, context)

					if err != nil {
						return err
					}

					if cfg.Budget != nil {
						synthesizer = budget.NewSynthesizer(p.Type, m.ID, synthesizer, cfg.Budget)
					}
					if _, ok := synthesizer.(otel.Synthesizer); !ok {
						synthesizer = otel.NewSynthesizer(p.Type, m.ID, synthesizer)
					}

					cfg.RegisterSynthesizer(id, synthesizer)

				case ModelTypeTranscriber:
					transcriber, err := createTranscriber(p, context)

					if err != nil {
						return err
					}

					if cfg.Budget != nil {
						transcriber = budget.NewTranscriber(p.Type, m.ID, transcriber, cfg.Budget)
					}
					if _, ok := transcriber.(otel.Transcriber); !ok {
						transcriber = otel.NewTranscriber(p.Type, m.ID, transcriber)
					}

					cfg.RegisterTranscriber(id, transcriber)

				default:
					return errors.New("invalid model type: " + id)
				}
			}
		}
	}

	if explicitDefault != "" {
		cfg.completer.defaultID = explicitDefault
	}

	if firstReranker != nil {
		cfg.reranker[""] = firstReranker
	}

	return nil
}

type providerConfig struct {
	Type string `yaml:"type"`

	URL   string `yaml:"url"`
	Token string `yaml:"token"`

	Vars  map[string]string `yaml:"vars"`
	Proxy *proxyConfig      `yaml:"proxy"`

	MaxRetries          *int  `yaml:"max_retries"`
	ReasoningSignatures *bool `yaml:"reasoning_signatures"`

	Models yaml.Node `yaml:"models"`
}

func normalizeURL(url string, suffix string) string {
	url = strings.TrimRight(url, "/")
	url = strings.TrimSuffix(url, suffix)

	return url + suffix
}
