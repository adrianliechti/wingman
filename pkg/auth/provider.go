package auth

import (
	"context"
	"net/http"
)

type contextKey string

const (
	UserContextKey    contextKey = "auth.user"
	EmailContextKey   contextKey = "auth.email"
	NameContextKey    contextKey = "auth.name"
	PeerContextKey    contextKey = "auth.peer"
	GroupsContextKey  contextKey = "auth.groups"
	SessionContextKey contextKey = "auth.session"
	TokenContextKey   contextKey = "auth.token"

	UnguardedContextKey contextKey = "auth.unguarded"
)

type Provider interface {
	Authenticate(ctx context.Context, r *http.Request) (context.Context, error)
}

func WithUnguarded(ctx context.Context) context.Context {
	return context.WithValue(ctx, UnguardedContextKey, true)
}

func Unguarded(ctx context.Context) bool {
	skip, _ := ctx.Value(UnguardedContextKey).(bool)
	return skip
}
