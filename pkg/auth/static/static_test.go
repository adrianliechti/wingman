package static

import (
	"net/http/httptest"
	"testing"

	"github.com/adrianliechti/wingman/pkg/auth"
)

func TestUnguardedRequiresToken(t *testing.T) {
	if _, err := New("", WithUnguarded()); err == nil {
		t.Fatal("expected error for empty token with unguarded")
	}
}

func TestUnguardedSetOnlyOnMatch(t *testing.T) {
	p, err := New("secret", WithUnguarded())

	if err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer secret")

	ctx, err := p.Authenticate(t.Context(), r)

	if err != nil {
		t.Fatal(err)
	}

	if !auth.Unguarded(ctx) {
		t.Fatal("skip guards not set for matching token")
	}

	r.Header.Set("Authorization", "Bearer wrong")

	ctx, err = p.Authenticate(t.Context(), r)

	if err == nil {
		t.Fatal("expected error for wrong token")
	}

	if auth.Unguarded(ctx) {
		t.Fatal("skip guards set for wrong token")
	}
}

func TestUnguardedNotSetByDefault(t *testing.T) {
	p, err := New("secret")

	if err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer secret")

	ctx, err := p.Authenticate(t.Context(), r)

	if err != nil {
		t.Fatal(err)
	}

	if auth.Unguarded(ctx) {
		t.Fatal("skip guards set without option")
	}
}
