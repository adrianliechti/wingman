package openai

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"

	"github.com/openai/openai-go/v4/azure"
	"github.com/openai/openai-go/v4/option"
)

type Config struct {
	url string

	token string
	model string

	client     *http.Client
	maxRetries *int
}

type Option func(*Config)

func WithClient(client *http.Client) Option {
	return func(c *Config) {
		c.client = client
	}
}

func WithToken(token string) Option {
	return func(c *Config) {
		c.token = token
	}
}

func WithMaxRetries(retries int) Option {
	return func(c *Config) {
		c.maxRetries = &retries
	}
}

// Match the destination hostname when choosing provider-specific request fields.
func (c *Config) endpointMatches(domains ...string) bool {
	endpoint, err := url.Parse(c.url)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(endpoint.Hostname(), "."))
	for _, domain := range domains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func (c *Config) isAzure() bool {
	return c.endpointMatches("openai.azure.com", "cognitiveservices.azure.com")
}

// isAzureResource reports whether the endpoint expects keys in an api-key
// header. Unlike isAzure it covers Foundry resources (services.ai.azure.com),
// which also host non-OpenAI models such as MAI-Transcribe.
func (c *Config) isAzureResource() bool {
	return c.endpointMatches("openai.azure.com", "cognitiveservices.azure.com", "services.ai.azure.com")
}

func (c *Config) isOpenAI() bool {
	return c.url == "" || c.endpointMatches("api.openai.com", "openai.azure.com", "cognitiveservices.azure.com")
}

// A proxy can expose GPT models too. Other compatible servers may reject
// strict schemas, so keep their portable function declarations.
func (c *Config) strictCustomTools() bool {
	model := strings.ToLower(c.model)
	return c.isOpenAI() || strings.HasPrefix(model, "gpt-5") || strings.HasPrefix(model, "gpt-6")
}

func (c *Config) init() {
	if c.url == "" {
		c.url = "https://api.openai.com/v1/"
	}

	if c.client == nil {
		c.client = provider.DefaultClient
	}

	c.url = strings.TrimRight(c.url, "/") + "/"
}

// Options returns SDK request options using a plain base URL.
// For Azure this sets the Api-Key header directly and assumes the URL
// already includes the deployment path or uses the v1 flat API.
// Used by: Completer, Responder, Embedder, Decider.
func (c *Config) Options() []option.RequestOption {
	c.init()

	options := []option.RequestOption{option.WithBaseURL(c.url)}
	client := c.client
	if c.token != "" {
		endpoint, _ := url.Parse(c.url)
		switch {
		case c.isAzure():
			options = append(options, option.WithHeader("Api-Key", c.token))
		case endpoint != nil && endpoint.Scheme == "http" && endpoint.Host != "":
			client = withHTTPBearer(client, endpoint.Host, c.token)
		default:
			options = append(options, option.WithAPIKey(c.token))
		}
	}
	return append(options, c.clientOptions(client)...)
}

// AzureOptions returns SDK request options using azure.WithEndpoint which
// handles deployment-based path rewriting. Required for Azure endpoints that
// are not yet available in the v1 flat API (audio, images).
// For non-Azure endpoints this falls back to Options().
// Used by: Synthesizer, Transcriber, Renderer.
func (c *Config) AzureOptions() []option.RequestOption {
	if !c.isAzure() {
		return c.Options()
	}
	c.init()

	options := append(c.clientOptions(c.client), azure.WithEndpoint(c.url, "2025-04-01-preview"))
	if c.token != "" {
		options = append(options, azure.WithAPIKey(c.token))
	}
	return options
}

func (c *Config) clientOptions(client *http.Client) []option.RequestOption {
	retries := 0 // Clients own retries unless explicitly configured.
	if c.maxRetries != nil {
		retries = *c.maxRetries
	}
	return []option.RequestOption{option.WithHTTPClient(client), option.WithMaxRetries(retries)}
}

// The SDK requires HTTPS for its bearer auth. Explicit HTTP upstreams attach
// the token in the configured transport and scope it to the original host.
func withHTTPBearer(client *http.Client, host, token string) *http.Client {
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	configured := *client
	configured.Transport = httpBearerTransport{next: transport, host: host, token: token}
	return &configured
}

type httpBearerTransport struct {
	next  http.RoundTripper
	host  string
	token string
}

func (t httpBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "http" && strings.EqualFold(req.URL.Host, t.host) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.next.RoundTrip(req)
}
