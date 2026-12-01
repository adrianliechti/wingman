package static

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/adrianliechti/wingman/pkg/auth"
)

type Provider struct {
	token string

	unguarded bool
}

type Option func(*Provider)

func WithUnguarded() Option {
	return func(p *Provider) {
		p.unguarded = true
	}
}

func New(token string, opts ...Option) (*Provider, error) {
	p := &Provider{
		token: token,
	}

	for _, opt := range opts {
		opt(p)
	}

	if p.unguarded && p.token == "" {
		return nil, errors.New("static authorizer with unguarded requires a token")
	}

	return p, nil
}

func (p *Provider) Authenticate(ctx context.Context, r *http.Request) (context.Context, error) {
	if p.token == "" {
		return ctx, nil
	}

	header := r.Header.Get("Authorization")

	if header == "" {
		return ctx, errors.New("missing authorization header")
	}

	token, ok := strings.CutPrefix(header, "Bearer ")

	if !ok {
		return ctx, errors.New("invalid authorization header")
	}

	if subtle.ConstantTimeCompare([]byte(token), []byte(p.token)) != 1 {
		return ctx, errors.New("invalid token")
	}

	if p.unguarded {
		ctx = auth.WithUnguarded(ctx)
	}

	if user := strings.TrimSpace(r.Header.Get("X-Forwarded-User")); user != "" {
		ctx = context.WithValue(ctx, auth.UserContextKey, user)
	}

	if email := strings.TrimSpace(r.Header.Get("X-Forwarded-Email")); email != "" {
		ctx = context.WithValue(ctx, auth.EmailContextKey, email)
	}

	if name := strings.TrimSpace(r.Header.Get("X-Forwarded-Name")); name != "" {
		ctx = context.WithValue(ctx, auth.NameContextKey, name)
	}

	var groups []string

	for g := range strings.SplitSeq(r.Header.Get("X-Forwarded-Groups"), ",") {
		if g = strings.TrimSpace(g); g != "" {
			groups = append(groups, g)
		}
	}

	if len(groups) > 0 {
		ctx = context.WithValue(ctx, auth.GroupsContextKey, groups)
	}

	return ctx, nil
}
