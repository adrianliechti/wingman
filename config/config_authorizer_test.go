package config

import "testing"

func TestAuthorizerUnguarded(t *testing.T) {
	if _, err := createAuthorizer(authorizerConfig{Type: "static", Token: "secret", Unguarded: true}); err != nil {
		t.Fatal(err)
	}

	if _, err := createAuthorizer(authorizerConfig{Type: "static", Unguarded: true}); err == nil {
		t.Fatal("expected error for static unguarded without token")
	}

	if _, err := createAuthorizer(authorizerConfig{Type: "header", Unguarded: true}); err == nil {
		t.Fatal("expected error for unguarded on header authorizer")
	}
}
