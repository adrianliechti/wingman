package openai

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/test/harness"

	"github.com/joho/godotenv"
)

const (
	DefaultWingmanURL = "http://localhost:4242/v1"
	DefaultOpenAIURL  = "https://api.openai.com/v1"
)

type Model struct {
	Name         string
	Capabilities harness.Capabilities
}

type Harness struct {
	Wingman harness.Endpoint
	OpenAI  harness.Endpoint
	Client  *harness.Client

	ReferenceModel string
}

func New(t *testing.T) *Harness {
	t.Helper()
	loadDotenv()

	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		t.Skip("OPENAI_API_KEY not set — skipping comparison tests")
	}

	return &Harness{
		Wingman:        harness.Endpoint{Name: "wingman", BaseURL: env("WINGMAN_BASE_URL", DefaultWingmanURL), APIKey: env("WINGMAN_API_KEY", "test-key")},
		OpenAI:         harness.Endpoint{Name: "openai", BaseURL: env("OPENAI_BASE_URL", DefaultOpenAIURL), APIKey: key},
		Client:         harness.NewClient(),
		ReferenceModel: env("TEST_OPENAI_REFERENCE_MODEL", "gpt-6.2-sol"),
	}
}

func (h *Harness) RequireConfigured(t *testing.T, model string) {
	t.Helper()
	harness.RequireConfigured(t, h.Wingman.BaseURL, h.Wingman.APIKey, model)
}

func ModelCapabilities(name string) harness.Capabilities {
	caps := modelCapabilities(name)
	caps.NoForcedToolChoice = harness.RejectsForcedToolChoice(name)

	return caps
}

func modelCapabilities(name string) harness.Capabilities {
	n := strings.ToLower(name)

	switch {
	case strings.Contains(n, "bedrock"):
		return harness.Capabilities{Thinking: true, StructuredOutput: true, Cache: true}

	case strings.Contains(n, "claude"):
		switch {
		case strings.Contains(n, "claude-3"):
			return harness.Capabilities{Thinking: true, StructuredOutput: true, Cache: true}
		case strings.Contains(n, "haiku-4-5"):
			return harness.Capabilities{StructuredOutput: true, Cache: true}
		case strings.Contains(n, "-4-0"), strings.Contains(n, "opus-4-1"), strings.Contains(n, "-4-5"):
			return harness.Capabilities{Thinking: true, StructuredOutput: true, Cache: true, TextEditor: true, ComputerUse: true, Shell: true}
		case strings.Contains(n, "opus-5-5"), strings.Contains(n, "sonnet-5-5"), strings.Contains(n, "opus-5-6"), strings.Contains(n, "sonnet-5-6"):
			// The Claude API accepts only computer_toolset_20260801 here,
			// which wingman does not translate yet.
			return harness.Capabilities{Thinking: true, StructuredOutput: true, Cache: true, TextEditor: true, Shell: true, Compaction: true}
		default:
			return harness.Capabilities{Thinking: true, StructuredOutput: true, Cache: true, TextEditor: true, ComputerUse: true, Shell: true, Compaction: true}
		}

	case strings.Contains(n, "gemini"):
		return harness.Capabilities{Thinking: true, StructuredOutput: true, Audio: true, ToolSearch: true, TextEditor: true, Shell: true}

	case strings.HasPrefix(n, "gpt-6"), strings.HasPrefix(n, "gpt-5.4"), strings.HasPrefix(n, "gpt-5.5"), strings.HasPrefix(n, "gpt-5.6"):
		return harness.Capabilities{Thinking: true, StructuredOutput: true, Cache: true, Compaction: true, TextEditor: true, Shell: true, ToolSearch: true, ComputerUse: true}

	case strings.HasPrefix(n, "gpt-5"):
		return harness.Capabilities{Thinking: true, StructuredOutput: true, Cache: true, Compaction: true, TextEditor: true, Shell: true}

	case strings.HasPrefix(n, "gpt"), strings.HasPrefix(n, "o3"), strings.HasPrefix(n, "o4"):
		return harness.Capabilities{Thinking: true, StructuredOutput: true, Cache: true}
	}

	return harness.Capabilities{StructuredOutput: true}
}

func DefaultModels() []Model {
	names := []string{"gpt-6.2-sol", "claude-sonnet-5-5", "bedrock-sonnet-5-5", "gemini-4-hydrogen"}
	if v := os.Getenv("TEST_OPENAI_MODELS"); v != "" {
		names = names[:0]
		for s := range strings.SplitSeq(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				names = append(names, s)
			}
		}
	}

	models := make([]Model, len(names))
	for i, name := range names {
		models[i] = Model{Name: name, Capabilities: ModelCapabilities(name)}
	}
	return models
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func loadDotenv() {
	dir, err := os.Getwd()
	if err != nil {
		return
	}
	for {
		path := filepath.Join(dir, ".env")
		if _, err := os.Stat(path); err == nil {
			_ = godotenv.Load(path)
			return
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}
