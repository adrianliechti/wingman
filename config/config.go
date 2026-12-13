package config

import (
	"context"
	"io"
	"os"

	"github.com/adrianliechti/wingman/pkg/auth"
	"github.com/adrianliechti/wingman/pkg/budget"
	"github.com/adrianliechti/wingman/pkg/extractor"
	"github.com/adrianliechti/wingman/pkg/guard"
	"github.com/adrianliechti/wingman/pkg/mcp"
	"github.com/adrianliechti/wingman/pkg/policy"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/researcher"
	"github.com/adrianliechti/wingman/pkg/scraper"
	"github.com/adrianliechti/wingman/pkg/searcher"
	"github.com/adrianliechti/wingman/pkg/segmenter"
	"github.com/adrianliechti/wingman/pkg/summarizer"
	"github.com/adrianliechti/wingman/pkg/tool"
	"github.com/adrianliechti/wingman/pkg/translator"

	"go.yaml.in/yaml/v4"
)

type Config struct {
	Address string

	Policy      policy.Provider
	Authorizers []auth.Provider
	Budget      budget.Provider

	models          map[string]provider.Model
	modelOrder      []string
	modelVisibility map[string]modelVisibility

	completer   modelRegistry[provider.Completer]
	decider     modelRegistry[provider.Decider]
	embedder    map[string]provider.Embedder
	renderer    map[string]provider.Renderer
	reranker    map[string]provider.Reranker
	realtime    map[string]provider.Realtime
	synthesizer map[string]provider.Synthesizer
	transcriber map[string]provider.Transcriber

	extractor  map[string]extractor.Provider
	segmenter  map[string]segmenter.Provider
	summarizer map[string]summarizer.Provider
	translator map[string]translator.Provider

	guard map[string]guard.Provider

	scraper    map[string]scraper.Provider
	searcher   map[string]searcher.Provider
	researcher map[string]researcher.Provider

	tools  map[string]tool.Provider
	agents map[string]provider.Completer

	mcps map[string]mcp.Provider
}

// Close drains accepted budget reports and releases the budget connection.
func (c *Config) Close() error {
	if closer, ok := c.Budget.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Shutdown is Close bounded by ctx.
func (c *Config) Shutdown(ctx context.Context) error {
	if s, ok := c.Budget.(interface{ Shutdown(context.Context) error }); ok {
		return s.Shutdown(ctx)
	}
	return c.Close()
}

func Parse(path string) (*Config, error) {
	file, err := parseFile(path)

	if err != nil {
		return nil, err
	}

	c := &Config{
		Address:         ":8080",
		modelVisibility: make(map[string]modelVisibility),
	}

	if err := c.registerAuthorizer(file); err != nil {
		return nil, err
	}

	if err := c.registerPolicies(file); err != nil {
		return nil, err
	}

	if err := c.registerBudget(file); err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = c.Close()
		}
	}()

	if err := c.registerProviders(file); err != nil {
		return nil, err
	}

	if err := c.registerRouters(file); err != nil {
		return nil, err
	}

	if err := c.registerExtractors(file); err != nil {
		return nil, err
	}

	if err := c.registerGuards(file); err != nil {
		return nil, err
	}

	if err := c.registerScrapers(file); err != nil {
		return nil, err
	}

	if err := c.registerSegmenters(file); err != nil {
		return nil, err
	}

	if err := c.registerSummarizers(file); err != nil {
		return nil, err
	}

	if err := c.registerSearchers(file); err != nil {
		return nil, err
	}

	if err := c.registerTranslators(file); err != nil {
		return nil, err
	}

	if err := c.registerResearchers(file); err != nil {
		return nil, err
	}

	if err := c.registerTools(file); err != nil {
		return nil, err
	}

	if err := c.registerAgents(file); err != nil {
		return nil, err
	}

	if err := c.registerMCP(file); err != nil {
		return nil, err
	}

	ready = true
	return c, nil
}

type configFile struct {
	Authorizers []authorizerConfig `yaml:"authorizers"`

	Policy *policyConfig `yaml:"policy"`
	Budget *budgetConfig `yaml:"budget"`

	Providers []providerConfig `yaml:"providers"`

	Extractors  yaml.Node `yaml:"extractors"`
	Segmenters  yaml.Node `yaml:"segmenters"`
	Summarizers yaml.Node `yaml:"summarizers"`
	Translators yaml.Node `yaml:"translators"`

	Guards yaml.Node `yaml:"guards"`

	Scrapers    yaml.Node `yaml:"scrapers"`
	Searchers   yaml.Node `yaml:"searchers"`
	Researchers yaml.Node `yaml:"researchers"`

	Tools  yaml.Node `yaml:"tools"`
	Agents yaml.Node `yaml:"agents"`

	Routers yaml.Node `yaml:"routers"`

	MCPs yaml.Node `yaml:"mcps"`
}

func decodeStrict(node *yaml.Node, out any) error {
	if node.Kind == yaml.AliasNode {
		return decodeStrict(node.Alias, out)
	}

	if node.IsZero() {
		return nil
	}

	data, err := yaml.Marshal(node)

	if err != nil {
		return err
	}

	return yaml.Load(data, out, yaml.WithKnownFields())
}

// configIDs preserves declaration order without treating mapping values as IDs.
// Provider model lists also accept a sequence of IDs.
func configIDs(node *yaml.Node) []string {
	if node.Kind == yaml.AliasNode {
		return configIDs(node.Alias)
	}

	var ids []string
	step := 1
	if node.Kind == yaml.MappingNode {
		step = 2
	}
	for i := 0; i < len(node.Content); i += step {
		ids = append(ids, node.Content[i].Value)
	}
	return ids
}

func parseFile(path string) (*configFile, error) {
	data, err := os.ReadFile(path)

	if err != nil {
		return nil, err
	}

	data = []byte(os.ExpandEnv(string(data)))

	var config configFile

	if err := yaml.Load(data, &config, yaml.WithKnownFields()); err != nil {
		return nil, err
	}

	return &config, nil
}
