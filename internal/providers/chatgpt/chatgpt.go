// Package chatgpt routes Responses API traffic to the ChatGPT Codex backend,
// billed against a ChatGPT subscription instead of an OpenAI Platform API key.
//
// The upstream is the endpoint the Codex CLI itself calls when signed in with
// ChatGPT. It speaks a deliberately narrow dialect of the Responses API — a
// strict parameter allowlist, streaming only, no stored responses — so all the
// adaptation lives in request.go and stream.go and never leaks into GoModel's
// OpenAI-compatible surface.
package chatgpt

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

// defaultBaseURL is the Codex backend served to ChatGPT subscribers. Override
// with CHATGPT_BASE_URL.
const defaultBaseURL = "https://chatgpt.com/backend-api/codex"

// sessionHeader carries the conversation id, as the Codex CLI sends it. The
// backend routes its prompt cache on this header: measured against chatgpt.com,
// prompt_cache_key alone gets no cache hits, the header alone gets them all.
const sessionHeader = "session-id"

// defaultModels lists the models a ChatGPT subscription may call through the
// Codex backend. The backend exposes no /models endpoint, so the inventory is
// declared here and overridden with CHATGPT_MODELS when a plan serves a
// different set. gpt-5.4 and gpt-5.4-mini are deliberately absent: OpenAI
// withdraws them from ChatGPT-authenticated Codex on 2026-08-31.
var defaultModels = []string{"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-5.5"}

// Registration provides factory registration for the ChatGPT subscription
// provider. The "chatgpt" type derives CHATGPT_API_KEY, CHATGPT_BASE_URL, and
// CHATGPT_MODELS by convention.
var Registration = providers.Registration{
	Type: "chatgpt",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL:  defaultBaseURL,
		AllowAPIKeyless: true,
		CredentialFields: []providers.CredentialField{
			{Name: providers.CredentialFieldAPIKeys},
			{Name: providers.CredentialFieldRefreshToken},
			{Name: providers.CredentialFieldBaseURL, Advanced: true},
		},
	},
}

// Provider implements the core.Provider interface for the ChatGPT Codex
// backend. Only the Responses surface is served: the upstream has no chat
// completions, embeddings, or models endpoint, and advertising them would
// route traffic that can only fail.
type Provider struct {
	client *llmclient.Client
	tokens *tokenSource
	models []string
}

var _ core.Provider = (*Provider)(nil)

// New creates a new ChatGPT subscription provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	p := &Provider{
		tokens: newTokenSource(cfg, opts),
		models: resolveModels(opts.Models),
	}
	p.client = llmclient.NewWithOptionalHTTPClient(opts.HTTPClient, llmclient.Config{
		ProviderName:   opts.ClientName("chatgpt"),
		BaseURL:        providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
		Retry:          opts.Resilience.Retry,
		Hooks:          opts.Hooks,
		CircuitBreaker: opts.Resilience.CircuitBreaker,
	}, nil)
	return p
}

// resolveModels returns the operator-configured inventory when present,
// otherwise the shipped default.
func resolveModels(configured []string) []string {
	if len(configured) > 0 {
		return configured
	}
	return defaultModels
}

// SetBaseURL overrides the upstream endpoint.
func (p *Provider) SetBaseURL(url string) { p.client.SetBaseURL(url) }

// ListModels returns the declared inventory. The Codex backend has no /models
// endpoint, so nothing is fetched upstream.
func (p *Provider) ListModels(_ context.Context) (*core.ModelsResponse, error) {
	created := time.Now().Unix()
	models := make([]core.Model, 0, len(p.models))
	for _, id := range p.models {
		models = append(models, core.Model{ID: id, Object: "model", OwnedBy: "chatgpt", Created: created})
	}
	return &core.ModelsResponse{Object: "list", Data: models}, nil
}

// Responses serves a non-streaming request by collapsing the upstream stream:
// the Codex backend rejects `stream: false`, so GoModel streams on the client's
// behalf and returns the final response object.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	stream, err := p.StreamResponses(ctx, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	resp, err := collapseResponsesStream(stream)
	if err != nil {
		return nil, err
	}
	core.EnsureModel(&resp.Model, req.Model)
	return resp, nil
}

// StreamResponses forwards the request to the Codex backend and returns its SSE
// stream unchanged. A rejected access token gets one refresh-token grant, then
// one retried request.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("responses request is required", nil)
	}
	stripEncrypted := core.IsCrossProviderFailover(ctx)
	stream, err := p.streamResponsesOnce(ctx, req, stripEncrypted)
	if err != nil && !stripEncrypted && providers.IsInvalidEncryptedContentError(err) && providers.InputHasEncryptedReasoning(req.Input) {
		slog.Debug("retrying responses request without unverifiable encrypted_content", "provider", "chatgpt")
		// The repaired retry changes the request body, so it must not reuse
		// the caller's Idempotency-Key.
		stream, err = p.streamResponsesOnce(core.WithIdempotencyKey(ctx, ""), req, true)
	}
	return stream, err
}

func (p *Provider) streamResponsesOnce(ctx context.Context, req *core.ResponsesRequest, stripEncrypted bool) (io.ReadCloser, error) {
	body, err := newUpstreamRequest(ctx, req, stripEncrypted)
	if err != nil {
		return nil, err
	}
	token, err := p.tokens.Token(ctx, false)
	if err != nil {
		return nil, err
	}
	headers, err := authHeaders(token)
	if err != nil {
		return nil, err
	}
	if id := cacheSessionID(ctx, body); id != "" {
		headers.Set(sessionHeader, id)
	}
	stream, err := p.client.DoStream(ctx, llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  "/responses",
		Operation: llmclient.OperationChat,
		Model:     req.Model,
		Stream:    true,
		Body:      body,
		Headers:   headers,
	})
	if err == nil {
		return stream, nil
	}
	if !isAuthenticationError(err) || !p.tokens.Refreshable() {
		return nil, err
	}
	token, err = p.tokens.Token(ctx, true)
	if err != nil {
		return nil, err
	}
	headers, err = authHeaders(token)
	if err != nil {
		return nil, err
	}
	if id := cacheSessionID(ctx, body); id != "" {
		headers.Set(sessionHeader, id)
	}
	stream, err = p.client.DoStream(ctx, llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  "/responses",
		Operation: llmclient.OperationChat,
		Model:     req.Model,
		Stream:    true,
		Body:      body,
		Headers:   headers,
	})
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// cacheSessionID returns the session-id header value: the session GoModel
// detected, else the prompt_cache_key being sent — the Codex CLI sends the same
// value in both. A key carrying control characters is not a valid header value
// and is left out of the header rather than failing the request.
func cacheSessionID(ctx context.Context, body *core.ResponsesRequest) string {
	if id := core.SessionIDFromContext(ctx); id != "" {
		return id
	}
	var key string
	if err := json.Unmarshal(body.ExtraFields.Lookup(promptCacheKeyField), &key); err != nil {
		return ""
	}
	key = strings.TrimSpace(key)
	if strings.ContainsFunc(key, unicode.IsControl) {
		return ""
	}
	return key
}

// ChatCompletion serves a chat request by translating it onto the Responses
// API. The ChatGPT Codex backend has no chat completions endpoint, so every
// chat request goes through the OpenAI provider's chat-to-Responses
// translation, which renders the result back as a chat completion.
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	return openai.ChatViaResponses(ctx, p, req, "chatgpt")
}

// StreamChatCompletion is ChatCompletion for streaming requests: the
// Responses stream is converted into chat completion chunks.
func (p *Provider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	return openai.StreamChatViaResponses(ctx, p, req, "chatgpt")
}

// Embeddings is unsupported: the Codex backend exposes no embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, unsupported("embeddings")
}

// unsupportedOperationCode marks a surface the upstream does not implement. It
// mirrors the router's unsupported_response_operation code, which covers
// response operations specifically, so callers can tell "this provider cannot
// do that" apart from "your request was malformed".
const unsupportedOperationCode = "unsupported_provider_operation"

// unsupported reports a surface the Codex backend does not serve.
func unsupported(surface string) error {
	return core.NewInvalidRequestErrorWithStatus(http.StatusNotImplemented,
		"chatgpt serves only the Responses API; "+surface+" are not available on a ChatGPT subscription",
		nil).WithCode(unsupportedOperationCode)
}

// authHeaders builds the per-request credential headers. The account ID is
// derived from the token itself, so a subscription needs no extra configuration.
func authHeaders(token string) (http.Header, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, core.NewAuthenticationError("chatgpt",
			"missing ChatGPT access token; set CHATGPT_API_KEY to the token from your Codex sign-in")
	}
	headers := http.Header{"Authorization": []string{"Bearer " + token}}
	if accountID := accountIDFromToken(token); accountID != "" {
		headers.Set("chatgpt-account-id", accountID)
	}
	return headers, nil
}
