package xai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"

	"github.com/google/uuid"
)

var _ provider.Renderer = (*Renderer)(nil)

type Renderer struct {
	*Config
}

func NewRenderer(model string, options ...Option) (*Renderer, error) {
	cfg := &Config{
		url:   "https://api.x.ai/v1",
		model: model,
	}

	for _, option := range options {
		option(cfg)
	}

	if cfg.client == nil {
		cfg.client = provider.DefaultClient
	}

	return &Renderer{
		Config: cfg,
	}, nil
}

func (r *Renderer) Render(ctx context.Context, input string, options *provider.RenderOptions) (*provider.Rendering, error) {
	if options == nil {
		options = new(provider.RenderOptions)
	}

	if err := provider.ValidateImageRenderOptions(options); err != nil {
		return nil, err
	}

	prompt, images, err := provider.EmulateEditGuides(input, options.Images, options.Mask, options.Markup)
	if err != nil {
		return nil, err
	}
	if len(images) > 5 {
		return nil, provider.InvalidRequest(errors.New("xAI accepts up to five edit images including mask and markup references"))
	}

	body := imageRequest{
		Model: r.model, Prompt: prompt, ResponseFormat: "b64_json", AspectRatio: options.Aspect,
	}
	path := "/images/generations"
	if len(images) == 0 {
		if options.Resolution == provider.Resolution1K || options.Resolution == provider.Resolution2K {
			body.Resolution = strings.ToLower(string(options.Resolution))
		}
		if options.Quality == provider.QualityLow || options.Quality == provider.QualityMedium {
			body.Quality = options.Quality
		}
	} else {
		path = "/images/edits"
		for _, img := range images {
			mime := img.ContentType
			if mime == "" {
				mime = "image/png"
			}
			body.Images = append(body.Images, imageInput{
				Type: "image_url",
				URL:  fmt.Sprintf("data:%s;base64,%s", mime, base64.StdEncoding.EncodeToString(img.Content)),
			})
		}
		if len(body.Images) == 1 {
			body.Image = &body.Images[0]
			body.Images = nil
		}
	}

	var result imageResponse
	if err := r.do(ctx, r.url+path, body, &result); err != nil {
		return nil, err
	}
	if len(result.Data) == 0 {
		return nil, errors.New("no image data in response")
	}
	data, err := r.getData(ctx, result.Data[0])
	if err != nil {
		return nil, err
	}
	return &provider.Rendering{
		ID: uuid.NewString(), Model: r.model, Content: data, ContentType: http.DetectContentType(data),
	}, nil
}

type imageRequest struct {
	Model          string               `json:"model"`
	Prompt         string               `json:"prompt"`
	ResponseFormat string               `json:"response_format"`
	AspectRatio    provider.AspectRatio `json:"aspect_ratio,omitzero"`
	Resolution     string               `json:"resolution,omitzero"`
	Quality        provider.Quality     `json:"quality,omitzero"`
	Image          *imageInput          `json:"image,omitempty"`
	Images         []imageInput         `json:"images,omitempty"`
}

type imageInput struct {
	URL  string `json:"url"`
	Type string `json:"type"`
}

type imageResponse struct {
	Data []imageData `json:"data"`
}

type imageData struct {
	URL     string `json:"url,omitzero"`
	B64JSON string `json:"b64_json,omitzero"`
}

func (r *Renderer) do(ctx context.Context, url string, body any, result any) error {
	data, err := json.Marshal(body)

	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))

	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")

	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}

	resp, err := r.client.Do(req)

	if err != nil {
		return err
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)

		return &provider.ProviderError{
			Kind:    provider.ErrorKindForStatus(resp.StatusCode),
			Message: string(body),
		}
	}

	return json.UnmarshalRead(resp.Body, result)
}

func (r *Renderer) getData(ctx context.Context, image imageData) ([]byte, error) {
	if image.B64JSON != "" {
		return base64.StdEncoding.DecodeString(image.B64JSON)
	}

	if image.URL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, image.URL, nil)

		if err != nil {
			return nil, err
		}

		resp, err := r.client.Do(req)

		if err != nil {
			return nil, err
		}

		defer resp.Body.Close()

		return io.ReadAll(resp.Body)
	}

	return nil, errors.New("no image data in response")
}
