// Package imagineart provides ImagineArt API integration for the gateway.
// ImagineArt is an image and video generation service: it has no chat,
// Responses, or embeddings surface. Image generation is served through the
// OpenAI-compatible images endpoint; video generation and the rest of the
// native API are reachable through passthrough.
package imagineart

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

const defaultBaseURL = "https://api.imagine.art/v1"

// Registration provides factory registration for the ImagineArt provider.
var Registration = providers.Registration{
	Type:                        "imagineart",
	New:                         New,
	PassthroughSemanticEnricher: passthroughSemanticEnricher,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements image generation and native passthrough against the
// ImagineArt API. Chat, Responses, and embeddings return
// invalid_request_error because ImagineArt has no such endpoints.
type Provider struct {
	client *llmclient.Client
	keys   *providers.Keyring

	// pollInterval and pollTimeout bound the asynchronous generation poll
	// in CreateImage. They are fields so tests can shrink them.
	pollInterval time.Duration
	pollTimeout  time.Duration
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.ImageProvider       = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates an ImagineArt provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	p := &Provider{
		keys:         opts.Keyring(cfg.APIKey),
		pollInterval: 3 * time.Second,
		pollTimeout:  10 * time.Minute,
	}
	clientCfg := llmclient.Config{
		ProviderName:   opts.ClientName("imagineart"),
		BaseURL:        providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
		Retry:          opts.Resilience.Retry,
		Hooks:          opts.Hooks,
		CircuitBreaker: opts.Resilience.CircuitBreaker,
	}
	p.client = llmclient.NewWithOptionalHTTPClient(opts.HTTPClient, clientCfg, p.setHeaders)
	return p
}

// SetBaseURL allows configuring a custom base URL for the provider.
func (p *Provider) SetBaseURL(url string) {
	p.client.SetBaseURL(url)
}

// pinnedKeyContextKey carries the API key a multi-request operation must keep
// using, so key rotation cannot split a job across accounts: a generation
// submitted under one account's key may not be readable under another's.
type pinnedKeyContextKey struct{}

// pinKey selects the credential for one job and returns a context carrying
// it. Rotation still spreads independent jobs across the configured keys.
func (p *Provider) pinKey(ctx context.Context) context.Context {
	return context.WithValue(ctx, pinnedKeyContextKey{}, p.keys.NextForContext(ctx))
}

// setHeaders resolves the credential per request rather than capturing it, so
// several configured keys rotate across calls. A pinned key wins, keeping a
// job's submission, polls, and retries on the account that started it.
func (p *Provider) setHeaders(req *http.Request) {
	key, pinned := req.Context().Value(pinnedKeyContextKey{}).(string)
	if !pinned {
		key = p.keys.NextForContext(req.Context())
	}
	providers.SetAuthHeaders(req, key, providers.AuthHeaderConfig{
		AuthScheme:      "Bearer ",
		RequestIDHeader: "X-Request-Id",
	})
}

// ChatCompletion reports that ImagineArt has no chat API.
func (p *Provider) ChatCompletion(_ context.Context, _ *core.ChatRequest) (*core.ChatResponse, error) {
	return nil, unsupported("chat completions")
}

// StreamChatCompletion reports that ImagineArt has no chat API.
func (p *Provider) StreamChatCompletion(_ context.Context, _ *core.ChatRequest) (io.ReadCloser, error) {
	return nil, unsupported("chat completions")
}

// Responses reports that ImagineArt has no Responses API.
func (p *Provider) Responses(_ context.Context, _ *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return nil, unsupported("the responses API")
}

// StreamResponses reports that ImagineArt has no Responses API.
func (p *Provider) StreamResponses(_ context.Context, _ *core.ResponsesRequest) (io.ReadCloser, error) {
	return nil, unsupported("the responses API")
}

// Embeddings reports that ImagineArt has no embeddings API.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, unsupported("embeddings")
}

func unsupported(surface string) error {
	return core.NewInvalidRequestError("imagineart does not support "+surface, nil)
}

// Passthrough forwards an ImagineArt-native request. It is what reaches the
// routes the OpenAI-compatible surface cannot express, above all video
// generation: POST /video/generate, then GET /generations/{id}/status.
func (p *Provider) Passthrough(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("passthrough request is required", nil)
	}
	return providers.ForwardPassthrough(ctx, p.client, providers.PassthroughEndpoint(req.Endpoint), req)
}
