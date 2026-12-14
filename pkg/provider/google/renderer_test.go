package google

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"reflect"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func TestNanoBanana3SVG(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-nano-banana-3:generateContent" {
			t.Error(r.URL.Path)
		}
		var body struct {
			GenerationConfig struct {
				ResponseModalities []string
				ImageConfig        map[string]string
			}
		}
		if err := json.UnmarshalRead(r.Body, &body, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Error(err)
		}
		want := map[string]string{"task": "SVG_LAYERING", "aspectRatio": "8:1", "imageSize": "8K", "background": "TRANSPARENT"}
		if !reflect.DeepEqual(body.GenerationConfig.ImageConfig, want) || !reflect.DeepEqual(body.GenerationConfig.ResponseModalities, []string{"TEXT", "IMAGE"}) {
			t.Errorf("generationConfig = %+v", body.GenerationConfig)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"cHJldmlldw=="}},{"thought":true,"inlineData":{"mimeType":"image/svg+xml","data":"dGhvdWdodA=="}},{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zy8+"}}]}}]}`)
	})
	r, err := NewRenderer("gemini-nano-banana-3", WithToken("test"), WithClient(client))
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Render(t.Context(), "Draw a mountain", &provider.RenderOptions{
		Format: provider.ImageFormatSVG, Resolution: provider.Resolution8K, Aspect: provider.AspectRatio8x1, Background: provider.BackgroundTransparent,
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(result.Content) != "<svg/>" || result.ContentType != "image/svg+xml" {
		t.Fatalf("result type %q, content %q", result.ContentType, result.Content)
	}
}

func TestRendererAspects(t *testing.T) {
	tests := []struct {
		model  string
		aspect provider.AspectRatio
		want   string
	}{
		{"gemini-nano-banana-2.1", provider.AspectRatio1x4, "1:4"},
		{"gemini-3.1-flash-image", provider.AspectRatio8x1, "8:1"},
		{"gemini-3.1-flash-lite-image", provider.AspectRatio16x9, "16:9"},
		{"gemini-3-pro-image", provider.AspectRatio1x4, "9:16"},
		{"gemini-3-pro-image-preview", provider.AspectRatio8x1, "21:9"},
		{"gemini-2.5-flash-image", provider.AspectRatio4x1, "21:9"},
		{"gemini-2.5-flash-image", "", ""},
		{"custom-image-model", provider.AspectRatio8x1, "21:9"},
	}

	for _, tt := range tests {
		r := &Renderer{Config: &Config{model: tt.model}}

		config := imageConfig(&provider.RenderOptions{Aspect: tt.aspect}, r.aspects())

		var got string

		if config.ImageConfig != nil {
			got = config.ImageConfig.AspectRatio
		}
		if len(config.ResponseModalities) != 1 || config.ResponseModalities[0] != "IMAGE" {
			t.Errorf("%s: must explicitly request image output", tt.model)
		}
		if config.Store == nil || *config.Store {
			t.Errorf("%s: request logging must be disabled", tt.model)
		}

		if got != tt.want {
			t.Errorf("%s aspect=%q: got %q, want %q", tt.model, tt.aspect, got, tt.want)
		}
	}
}
