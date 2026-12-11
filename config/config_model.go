package config

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"

	"go.yaml.in/yaml/v4"
)

func (cfg *Config) RegisterModel(id string) {
	if cfg.models == nil {
		cfg.models = make(map[string]provider.Model)
	}

	if _, ok := cfg.models[id]; ok {
		return
	}

	cfg.models[id] = provider.Model{
		ID: id,
	}
}

type modelVisibility string

const (
	visibilityPublic   modelVisibility = "public"
	visibilityHidden   modelVisibility = "hidden"
	visibilityInternal modelVisibility = "internal"
)

func (cfg *Config) registerModelVisibility(id string, visibility modelVisibility) error {
	if visibility == "" {
		visibility = visibilityPublic
	}
	switch visibility {
	case visibilityPublic, visibilityHidden, visibilityInternal:
	default:
		return fmt.Errorf("model %q: invalid visibility %q (expected public, hidden, or internal)", id, visibility)
	}
	if id == "" && visibility != visibilityPublic {
		return fmt.Errorf("model visibility %q requires a model ID", visibility)
	}
	if existing, ok := cfg.modelVisibility[id]; ok && existing != visibility {
		return fmt.Errorf("model %q has conflicting visibility %q and %q", id, existing, visibility)
	}
	cfg.modelVisibility[id] = visibility
	return nil
}

func (cfg *Config) isInternalModel(id string) bool {
	return cfg.modelVisibility[id] == visibilityInternal
}

func (cfg *Config) Models() []provider.Model {
	var result []provider.Model

	for id, m := range cfg.models {
		switch cfg.modelVisibility[id] {
		case visibilityHidden, visibilityInternal:
			continue
		}
		result = append(result, m)
	}

	sort.SliceStable(result, func(i, j int) bool { return result[i].ID < result[j].ID })

	return result
}

func (cfg *Config) Model(id string) (*provider.Model, error) {
	if cfg.models != nil {
		if m, ok := cfg.models[id]; ok {
			return &m, nil
		}
	}

	return nil, errors.New("model not found: " + id)
}

type modelRegistry[T any] struct {
	models    map[string]T
	defaultID string
}

func (r *modelRegistry[T]) register(id string, model T, canDefault bool) {
	if r.models == nil {
		r.models = make(map[string]T)
	}
	if _, hasDefault := r.models[r.defaultID]; id == "" || (!hasDefault && canDefault) {
		r.defaultID = id
	}
	r.models[id] = model
}

func (r *modelRegistry[T]) resolveID(id string) string {
	if id == "" {
		return r.defaultID
	}
	return id
}

func (r *modelRegistry[T]) lookup(id string) (string, T, bool) {
	id = r.resolveID(id)
	model, ok := r.models[id]
	return id, model, ok
}

type ModelType string

const (
	ModelTypeAuto        ModelType = ""
	ModelTypeCompleter   ModelType = "completer"
	ModelTypeDecider     ModelType = "decider"
	ModelTypeEmbedder    ModelType = "embedder"
	ModelTypeRenderer    ModelType = "renderer"
	ModelTypeReranker    ModelType = "reranker"
	ModelTypeRealtime    ModelType = "realtime"
	ModelTypeSynthesizer ModelType = "synthesizer"
	ModelTypeTranscriber ModelType = "transcriber"
)

type modelConfig struct {
	ID string `yaml:"id"`

	Type       modelTypes      `yaml:"type"`
	Visibility modelVisibility `yaml:"visibility"`
	Default    bool            `yaml:"default"`

	Name        string `yaml:"name"`
	Description string `yaml:"description"`

	MaxRetries *int `yaml:"max_retries"`
}

type modelContext struct {
	ID string

	Name        string
	Description string

	Client     *http.Client
	MaxRetries *int
}

// modelTypes is one type or a list of them.
type modelTypes []ModelType

func (t *modelTypes) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.SequenceNode {
		return node.Decode((*[]ModelType)(t))
	}

	var value ModelType

	if err := node.Decode(&value); err != nil {
		return err
	}

	if value != ModelTypeAuto {
		*t = modelTypes{value}
	}

	return nil
}

func detectModelTypes(providerType, id string) []ModelType {
	primary := DetectModelType(id)

	if primary == ModelTypeAuto {
		return nil
	}

	types := []ModelType{primary}

	if strings.EqualFold(providerType, "openai") {
		// OpenAI also runs its file transcription models in realtime sessions.
		if primary == ModelTypeTranscriber {
			types = append(types, ModelTypeRealtime)
		}

		// OpenAI's Decisions API accepts this one model.
		if strings.EqualFold(id, "gpt-6-luna") {
			types = append(types, ModelTypeDecider)
		}
	}

	return types
}

func DetectModelType(id string) ModelType {
	realtime := []string{
		"realtime",
		"sonic",
		"-live",      // gemini-3.8-live, gemini-live-2.5-flash, gpt-live-transcribe, …
		"-streaming", // MAI-Transcribe-2-Streaming
		"native-audio",
	}

	completers := []string{
		"aya",
		"claude",
		"codestral",
		"command",
		"deepseek",
		"devstral",
		"dolphin",
		"falcon",
		"gemini",
		"gemma",
		"glm",
		"gpt",
		"grok",
		"hermes",
		"inkling",
		"kimi",
		"llama",
		"llava",
		"magistral",
		"mistral",
		"mixtral",
		"nemotron",
		"nova",
		"o1",
		"o3",
		"o4",
		"orca",
		"phi",
		"pixtral",
		"qwen",
		"stable-code",
		"stablelm",
		"starcoder",
		"vicuna",
		"wizardlm",
		"zephyr",
	}

	embedders := []string{
		"bge",
		"clip",
		"embed",
		"gte",
		"minilm",
	}

	rerankers := []string{
		"reranker",
	}

	deciders := []string{
		"decider",
		"decision",
		"jev",
	}

	renderers := []string{
		"gemini-omni-",
		"veo-",
		"seedance-",
		"hailuo-",
		"wan-",
		"dall-e",
		"flux",
		"gpt-image",
		"image",
		"nano-banana",
	}

	synthesizers := []string{
		"eleven",
		"lyria",
		"mai-voice",
		"stable-audio",
		"tts",
	}

	transcribers := []string{
		"transcribe",
		"voxtral",
		"whisper",
		"stt",
	}

	for _, val := range realtime {
		if strings.Contains(strings.ToLower(id), strings.ToLower(val)) {
			return ModelTypeRealtime
		}
	}

	for _, val := range synthesizers {
		if strings.Contains(strings.ToLower(id), strings.ToLower(val)) {
			return ModelTypeSynthesizer
		}
	}

	for _, val := range transcribers {
		if strings.Contains(strings.ToLower(id), strings.ToLower(val)) {
			return ModelTypeTranscriber
		}
	}

	for _, val := range renderers {
		if strings.Contains(strings.ToLower(id), strings.ToLower(val)) {
			return ModelTypeRenderer
		}
	}

	for _, val := range embedders {
		if strings.Contains(strings.ToLower(id), strings.ToLower(val)) {
			return ModelTypeEmbedder
		}
	}

	for _, val := range rerankers {
		if strings.Contains(strings.ToLower(id), strings.ToLower(val)) {
			return ModelTypeReranker
		}
	}

	for _, val := range deciders {
		if strings.Contains(strings.ToLower(id), strings.ToLower(val)) {
			return ModelTypeDecider
		}
	}

	for _, val := range completers {
		if strings.Contains(strings.ToLower(id), strings.ToLower(val)) {
			return ModelTypeCompleter
		}
	}

	return ModelTypeAuto
}
