package mistral

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/adrianliechti/wingman/pkg/extractor"
)

var _ extractor.Provider = &Client{}

type Client struct {
	client *http.Client

	url   string
	token string

	model string
}

func New(options ...Option) (*Client, error) {
	c := &Client{
		client: http.DefaultClient,

		url: "https://api.mistral.ai/v1/",

		model: "mistral-ocr-latest",
	}

	for _, option := range options {
		option(c)
	}
	if c.model == "" {
		return nil, errors.New("mistral: missing OCR model")
	}

	return c, nil
}

func (c *Client) Extract(ctx context.Context, file extractor.File, options *extractor.ExtractOptions) (*extractor.Document, error) {
	if options == nil {
		options = new(extractor.ExtractOptions)
	}

	mediaType, _, _ := mime.ParseMediaType(strings.TrimSpace(file.ContentType))
	mediaType = strings.ToLower(mediaType)
	if !slices.Contains(SupportedMimeTypes, mediaType) {
		mediaType = supportedFormats[strings.ToLower(filepath.Ext(file.Name))]
	}
	if mediaType == "" {
		return nil, extractor.ErrUnsupported
	}

	dataurl := "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(file.Content)
	document := map[string]any{
		"type":         "document_url",
		"document_url": dataurl,
	}
	if file.Name != "" {
		document["document_name"] = file.Name
	}
	if strings.HasPrefix(mediaType, "image/") {
		document = map[string]any{
			"type":      "image_url",
			"image_url": dataurl,
		}
	}

	body := map[string]any{
		"model": c.model,

		"document":       document,
		"include_blocks": !options.TextOnly,
	}
	// Foundry deployments of OCR 4.0 can return boxes without block-level scores.
	if !options.TextOnly && !isAzure(c.url) {
		body["confidence_scores_granularity"] = "block"
	}

	resp, err := c.request(ctx, body)
	if err != nil {
		return nil, err
	}
	// Older deployments may reject a layout option during request validation.
	// Retry once without the unsupported option, keeping boxes when possible.
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
		validationErr := convertError(resp)
		resp.Body.Close()
		if strings.Contains(validationErr.Error(), "include_blocks") {
			delete(body, "include_blocks")
		} else if body["confidence_scores_granularity"] == nil || !strings.Contains(validationErr.Error(), "confidence_scores_granularity") {
			return nil, validationErr
		}
		delete(body, "confidence_scores_granularity")
		resp, err = c.request(ctx, body)
		if err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, convertError(resp)
	}

	var response Response
	if err := json.UnmarshalRead(resp.Body, &response); err != nil {
		return nil, err
	}

	return convertResult(&response), nil
}

func (c *Client) request(ctx context.Context, body map[string]any) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.url, "/")+"/ocr", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	if c.token != "" {
		if isAzure(c.url) {
			req.Header.Set("api-key", c.token)
		} else {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
	}

	return c.client.Do(req)
}

func convertResult(response *Response) *extractor.Document {
	result := &extractor.Document{
		Pages:  []extractor.Page{},
		Blocks: []extractor.Block{},
	}

	var builder strings.Builder

	for _, p := range response.Pages {
		page := extractor.Page{
			Page: p.Index + 1,
		}

		if p.Dimensions != nil {
			page.Unit = "pixel"
			page.Width = float64(p.Dimensions.Width)
			page.Height = float64(p.Dimensions.Height)
		}

		start := len(result.Blocks)
		for _, block := range p.Blocks {
			if polygon := block.polygon(); polygon != nil {
				result.Blocks = append(result.Blocks, extractor.Block{
					Page:    page.Page,
					Text:    block.Content,
					Score:   block.ConfidenceScores.AverageContent,
					Polygon: polygon,
				})
			}
		}
		// Older models can locate images even when they return no text boxes.
		if len(result.Blocks) == start {
			if p.Markdown != "" {
				result.Blocks = append(result.Blocks, extractor.Block{Page: page.Page, Text: p.Markdown})
			}
			for _, image := range p.Images {
				if polygon := image.polygon(); polygon != nil {
					result.Blocks = append(result.Blocks, extractor.Block{Page: page.Page, Polygon: polygon})
				}
			}
		}

		if p.Markdown != "" {
			if builder.Len() > 0 {
				builder.WriteString("\n\n")
			}

			builder.WriteString(p.Markdown)
		}

		result.Pages = append(result.Pages, page)
	}

	result.Text = strings.TrimSpace(builder.String())

	return result
}

func (b Block) polygon() [][2]float64 {
	if b.TopLeftX == nil || b.TopLeftY == nil || b.BottomRightX == nil || b.BottomRightY == nil {
		return nil
	}
	return extractor.RectanglePolygon(*b.TopLeftX, *b.TopLeftY, *b.BottomRightX, *b.BottomRightY)
}

func (c *Client) ExtractCapabilities() extractor.Capabilities {
	return extractor.Capabilities{
		MediaTypes: slices.Clone(SupportedMimeTypes),
		Extensions: slices.Clone(SupportedExtensions),
	}
}

// isAzure reports whether the endpoint is an Azure Foundry deployment of the
// Mistral OCR API, which takes the key in an api-key header.
func isAzure(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), ".azure.com")
}

func convertError(resp *http.Response) error {
	data, _ := io.ReadAll(resp.Body)

	if len(data) == 0 {
		return errors.New(http.StatusText(resp.StatusCode))
	}

	return errors.New(string(data))
}
