package config

import (
	"errors"
	"strings"

	"github.com/adrianliechti/wingman/pkg/auth"
	"github.com/adrianliechti/wingman/pkg/auth/anonymous"
	"github.com/adrianliechti/wingman/pkg/auth/header"
	"github.com/adrianliechti/wingman/pkg/auth/oidc"
	"github.com/adrianliechti/wingman/pkg/auth/static"
)

type authorizerConfig struct {
	Type string `yaml:"type"`

	Token string `yaml:"token"`

	Issuer   string `yaml:"issuer"`
	Audience string `yaml:"audience"`

	Unguarded bool `yaml:"unguarded"`
}

func (c *Config) registerAuthorizer(f *configFile) error {
	for _, a := range f.Authorizers {
		authorizer, err := createAuthorizer(a)

		if err != nil {
			return err
		}

		c.Authorizers = append(c.Authorizers, authorizer)
	}

	return nil
}

func createAuthorizer(cfg authorizerConfig) (auth.Provider, error) {
	if cfg.Unguarded && !strings.EqualFold(cfg.Type, "static") {
		return nil, errors.New("unguarded is only supported for static authorizers")
	}

	switch strings.ToLower(cfg.Type) {
	case "anonymous":
		return anonymousAuthorizer(cfg)

	case "header":
		return headerAuthorizer(cfg)

	case "static":
		return staticAuthorizer(cfg)

	case "oidc":
		return oidcAuthorizer(cfg)

	default:
		return nil, errors.New("invalid authorizer type: " + cfg.Type)
	}
}

func anonymousAuthorizer(cfg authorizerConfig) (auth.Provider, error) {
	return anonymous.New()
}

func headerAuthorizer(cfg authorizerConfig) (auth.Provider, error) {
	return header.New()
}

func staticAuthorizer(cfg authorizerConfig) (auth.Provider, error) {
	var options []static.Option

	if cfg.Unguarded {
		options = append(options, static.WithUnguarded())
	}

	return static.New(cfg.Token, options...)
}

func oidcAuthorizer(cfg authorizerConfig) (auth.Provider, error) {
	return oidc.New(cfg.Issuer, cfg.Audience)
}
