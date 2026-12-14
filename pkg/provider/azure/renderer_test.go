package azure

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
)

func testPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeImage(w http.ResponseWriter, data []byte) {
	io.WriteString(w, `{"data":[{"b64_json":"`+base64.StdEncoding.EncodeToString(data)+`"}]}`)
}

func TestRenderGeneration(t *testing.T) {
	output := testPNG(t, 2, 2)

	for _, tt := range []struct {
		name    string
		model   string
		options *provider.RenderOptions
		want    map[string]any
	}{
		{"defaults", "MAI-Image-2.6", nil, map[string]any{}},
		{"aspect", "MAI-Image-2.6", &provider.RenderOptions{Aspect: provider.AspectRatio16x9}, map[string]any{"width": 1360.0, "height": 768.0}},
		{"resolution", "MAI-Image-2.6", &provider.RenderOptions{Resolution: provider.Resolution2K}, map[string]any{"width": 1536.0, "height": 1536.0}},
		{"wide 2K", "MAI-Image-2.6-Flash", &provider.RenderOptions{Aspect: provider.AspectRatio16x9, Resolution: provider.Resolution4K}, map[string]any{"width": 2048.0, "height": 1152.0}},
		{"transparent", "MAI-Image-2.7", &provider.RenderOptions{Background: provider.BackgroundTransparent}, map[string]any{"background": "transparent"}},
		{"transparent unsupported", "MAI-Image-2.6", &provider.RenderOptions{Background: provider.BackgroundTransparent}, map[string]any{}},
		{"opaque", "MAI-Image-2.7", &provider.RenderOptions{Background: provider.BackgroundOpaque}, map[string]any{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/mai/v1/images/generations" || r.URL.RawQuery != "" {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				if r.Header.Get("api-key") != "test-key" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("headers = %v", r.Header)
				}
				var body map[string]any
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Fatal(err)
				}
				want := map[string]any{"model": tt.model, "prompt": "a robot"}
				for k, v := range tt.want {
					want[k] = v
				}
				if len(body) != len(want) {
					t.Errorf("body = %v, want %v", body, want)
				}
				for k, v := range want {
					if body[k] != v {
						t.Errorf("%s = %v, want %v", k, body[k], v)
					}
				}
				writeImage(w, output)
			}))
			defer server.Close()

			r, err := NewRenderer(server.URL, tt.model, WithToken("test-key"))
			if err != nil {
				t.Fatal(err)
			}
			result, err := r.Render(context.Background(), "a robot", tt.options)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(result.Content, output) || result.ContentType != "image/png" || result.Model != tt.model || result.ID == "" {
				t.Errorf("rendering = %s %s %q", result.ContentType, result.Model, result.ID)
			}
		})
	}
}

func TestImageSize(t *testing.T) {
	for _, tt := range []struct {
		aspect        provider.AspectRatio
		resolution    provider.Resolution
		width, height int
	}{
		{"", provider.Resolution512, 768, 768},
		{"", provider.Resolution1K, 1024, 1024},
		{provider.AspectRatio1x1, "", 1024, 1024},
		{provider.AspectRatio9x16, "", 768, 1360},
		{provider.AspectRatio4x3, "", 1168, 880},
		{provider.AspectRatio21x9, "", 1792, 768},
		{provider.AspectRatio8x1, "", 3072, 768},
		{provider.AspectRatio1x8, provider.Resolution2K, 768, 3072},
		{provider.AspectRatio2x3, provider.Resolution2K, 1248, 1872},
	} {
		width, height := imageSize(tt.aspect, tt.resolution)
		if width != tt.width || height != tt.height {
			t.Errorf("%s %s = %dx%d, want %dx%d", tt.aspect, tt.resolution, width, height, tt.width, tt.height)
		}
		if width < imageMinEdge || height < imageMinEdge || width%imageStep != 0 || height%imageStep != 0 {
			t.Errorf("%s %s = %dx%d breaks the size rules", tt.aspect, tt.resolution, width, height)
		}
		if tt.resolution == provider.Resolution2K && width*height > 1536*1536 {
			t.Errorf("%s %s = %dx%d exceeds the 1536² budget", tt.aspect, tt.resolution, width, height)
		}
	}
}

func TestRenderEdit(t *testing.T) {
	source := testPNG(t, 4, 4)
	mask := testPNG(t, 4, 4)
	output := testPNG(t, 2, 2)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mai/v1/images/edits" || r.Header.Get("api-key") != "test-key" {
			t.Errorf("request = %s, api-key = %q", r.URL, r.Header.Get("api-key"))
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		if r.FormValue("model") != "MAI-Image-2.6" || r.FormValue("prompt") != provider.MaskInstruction+"\n\nadd a hat" {
			t.Errorf("fields = %v", r.MultipartForm.Value)
		}
		for _, key := range []string{"width", "height", "background"} {
			if _, ok := r.MultipartForm.Value[key]; ok {
				t.Errorf("edit sent %s", key)
			}
		}
		files := r.MultipartForm.File["image"]
		if len(files) != 2 {
			t.Fatalf("images = %d, want source and mask", len(files))
		}
		if files[0].Filename != "source.png" || files[0].Header.Get("Content-Type") != "image/png" || files[1].Header.Get("Content-Type") != "image/png" {
			t.Errorf("image parts = %v, %v", files[0].Header, files[1].Header)
		}
		writeImage(w, output)
	}))
	defer server.Close()

	r, err := NewRenderer(server.URL, "MAI-Image-2.6", WithToken("test-key"))
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Render(context.Background(), "add a hat", &provider.RenderOptions{
		Images:     []provider.File{{Name: "source.png", Content: source}},
		Mask:       &provider.File{Name: "mask.png", Content: mask, ContentType: "image/png"},
		Aspect:     provider.AspectRatio16x9,
		Background: provider.BackgroundTransparent,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(result.Content, output) {
		t.Error("unexpected edit result")
	}
}

func TestRenderRejectsRequests(t *testing.T) {
	r, err := NewRenderer("https://example.services.ai.azure.com", "MAI-Image-2.7", WithClient(&http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Error("invalid request reached Azure")
			return nil, errors.New("unexpected request")
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}

	images := make([]provider.File, 6)
	for i := range images {
		images[i] = provider.File{Content: testPNG(t, 1, 1)}
	}
	duration := provider.RenderOptions{Format: provider.RenderFormatMP4}

	for name, options := range map[string]*provider.RenderOptions{
		"too many images": {Images: images},
		"video":           &duration,
	} {
		if _, err := r.Render(context.Background(), "x", options); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestRenderErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		kind   provider.ErrorKind
	}{
		{"bad request", http.StatusBadRequest, `{"error":{"message":"invalid dimensions"}}`, provider.ErrorKindInvalidArgument},
		{"rate limit", http.StatusTooManyRequests, `{}`, provider.ErrorKindRateLimited},
		{"empty", http.StatusOK, `{"data":[]}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			defer server.Close()

			r, err := NewRenderer(server.URL, "MAI-Image-2.7")
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Render(context.Background(), "x", nil)
			if err == nil {
				t.Fatal("no error")
			}
			if tt.kind == "" {
				return
			}
			var perr *provider.ProviderError
			if !errors.As(err, &perr) || perr.Kind != tt.kind || perr.Message != tt.body {
				t.Errorf("error = %#v", err)
			}
		})
	}
}
