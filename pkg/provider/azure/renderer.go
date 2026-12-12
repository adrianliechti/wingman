package azure

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"

	"github.com/google/uuid"
)

var _ provider.Renderer = (*Renderer)(nil)

// Renderer generates and edits images with MAI image models deployed on an
// Azure AI Foundry resource (/mai/v1/images).
type Renderer struct {
	*Config
}

func NewRenderer(endpoint, model string, options ...Option) (*Renderer, error) {
	cfg, err := newConfig(endpoint, model, options...)
	if err != nil {
		return nil, err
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
		return nil, provider.InvalidRequest(errors.New("azure MAI image edits accept up to five images including mask and markup references"))
	}

	var req *http.Request

	if len(images) == 0 {
		req, err = r.generationRequest(ctx, prompt, options)
	} else {
		req, err = r.editRequest(ctx, prompt, images)
	}

	if err != nil {
		return nil, err
	}

	if r.token != "" {
		req.Header.Set("api-key", r.token)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send Azure MAI image request: %w", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, convertError(resp)
	}

	var result imageResponse

	if err := json.UnmarshalRead(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("decode Azure MAI image response: %w", err)
	}

	if len(result.Data) == 0 || result.Data[0].B64JSON == "" {
		return nil, provider.InvalidResponse("no image data in Azure MAI image response")
	}

	data, err := base64.StdEncoding.DecodeString(result.Data[0].B64JSON)
	if err != nil {
		return nil, provider.InvalidResponse("invalid image data in Azure MAI image response")
	}

	return &provider.Rendering{
		ID:    uuid.NewString(),
		Model: r.model,

		Content:     data,
		ContentType: http.DetectContentType(data),
	}, nil
}

func (r *Renderer) generationRequest(ctx context.Context, prompt string, options *provider.RenderOptions) (*http.Request, error) {
	body := imageRequest{
		Model:  r.model,
		Prompt: prompt,
	}

	if options.Aspect != "" || options.Resolution != "" {
		body.Width, body.Height = imageSize(options.Aspect, options.Resolution)
	}

	// Only MAI-Image-2.7 documents transparent backgrounds.
	if options.Background == provider.BackgroundTransparent && strings.Contains(strings.ToLower(r.model), "2.7") {
		body.Background = string(options.Background)
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url+"/mai/v1/images/generations", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")

	return req, nil
}

func (r *Renderer) editRequest(ctx context.Context, prompt string, images []provider.File) (*http.Request, error) {
	field := func(name, value string) provider.MultipartPart {
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q`, name))

		return provider.MultipartPart{Header: header, Content: strings.NewReader(value)}
	}

	parts := []provider.MultipartPart{
		field("model", r.model),
		field("prompt", prompt),
	}

	for i, image := range images {
		contentType := image.ContentType

		if contentType == "" {
			contentType = http.DetectContentType(image.Content)
		}

		name := image.Name

		if name == "" {
			name = fmt.Sprintf("image%d", i+1)
		}

		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", multipart.FileContentDisposition("image", name))
		header.Set("Content-Type", contentType)

		parts = append(parts, provider.MultipartPart{Header: header, Content: bytes.NewReader(image.Content)})
	}

	return provider.NewMultipartRequest(ctx, r.url+"/mai/v1/images/edits", parts...)
}

const (
	imageMinEdge = 768
	imageStep    = 16
)

// imageSize picks width and height for the aspect ratio (1:1 when unset,
// clamped to 1:4..4:1). Edges are at least 768 px. 1K targets 1024² pixels,
// the MAI-Image-2.5 limit; 2K and above target 1536², the MAI-Image-2.6 limit.
func imageSize(aspect provider.AspectRatio, resolution provider.Resolution) (int, int) {
	ratio := 1.0

	if r, ok := aspectRatio(aspect); ok {
		ratio = math.Min(math.Max(r, 0.25), 4)
	}

	edge := 1024.0

	switch resolution {
	case provider.Resolution512:
		edge = imageMinEdge
	case provider.Resolution2K, provider.Resolution4K, provider.Resolution8K:
		edge = 1536
	}

	width := edge * math.Sqrt(ratio)
	height := edge / math.Sqrt(ratio)

	if height < imageMinEdge {
		width, height = imageMinEdge*ratio, imageMinEdge
	}

	if width < imageMinEdge {
		width, height = imageMinEdge, imageMinEdge/ratio
	}

	return int(width/imageStep) * imageStep, int(height/imageStep) * imageStep
}

func aspectRatio(aspect provider.AspectRatio) (float64, bool) {
	var w, h float64

	if _, err := fmt.Sscanf(string(aspect), "%g:%g", &w, &h); err != nil || w <= 0 || h <= 0 {
		return 0, false
	}

	return w / h, true
}

type imageRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`

	Width  int `json:"width,omitzero"`
	Height int `json:"height,omitzero"`

	Background string `json:"background,omitzero"`
}

type imageResponse struct {
	Data []struct {
		B64JSON string `json:"b64_json"`
	} `json:"data"`
}
