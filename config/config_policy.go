package config

import (
	"context"
	"errors"
	"strings"

	"github.com/adrianliechti/wingman/pkg/policy"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/policy/opa"
)

type policyConfig struct {
	Type string `yaml:"type"`

	URL string `yaml:"url"`

	Path string `yaml:"path"`
}

func (cfg *Config) registerPolicies(f *configFile) error {
	cfg.Policy = noop.New()

	if f.Policy != nil {
		provider, err := createPolicy(*f.Policy)
		if err != nil {
			return err
		}
		cfg.Policy = provider
	}

	cfg.Policy = internalModelPolicy{base: cfg.Policy, visibility: cfg.modelVisibility}

	return nil
}

type internalModelPolicy struct {
	base       policy.Provider
	visibility map[string]modelVisibility
}

func (p internalModelPolicy) Verify(ctx context.Context, resource policy.Resource, id string, action policy.Action) error {
	if resource == policy.ResourceModel && action == policy.ActionAccess && p.visibility[id] == visibilityInternal {
		return policy.ErrAccessDenied
	}
	return p.base.Verify(ctx, resource, id, action)
}

func createPolicy(cfg policyConfig) (policy.Provider, error) {
	switch strings.ToLower(cfg.Type) {
	case "opa":
		return opaPolicy(cfg)

	default:
		return nil, errors.New("invalid policy type: " + cfg.Type)
	}
}

func opaPolicy(cfg policyConfig) (policy.Provider, error) {
	if cfg.URL != "" {
		return opa.NewClient(cfg.URL)
	}

	return opa.NewFile(cfg.Path)
}
