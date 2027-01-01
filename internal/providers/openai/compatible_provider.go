package openai

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

type RequestMutator func(*llmclient.Request)

type CompatibleProviderConfig struct {
	ProviderName string
	BaseURL      string
	// HTTPClient overrides the shared default client while retaining the
	// factory-provided retry, circuit-breaker, and observability settings.
	// Providers use this for transport-level concerns such as request signing.
	HTTPClient     *http.Client
	SetHeaders     func(*http.Request, string)
	RequestMutator RequestMutator
	// AdaptChatRequest rewrites the typed chat request before provider
	// dispatch on ChatCompletion and StreamChatCompletion. Providers use it
	// for parameter quirks (e.g. remapping reasoning effort levels) instead
	// of overriding the chat methods, so Responses-via-chat translation picks
	// the adaptation up automatically. It must not mutate its argument;
	// return a shallow copy when changes are needed.
	AdaptChatRequest func(*core.ChatRequest) (*core.ChatRequest, error)
	// ChatRequestHeaders returns extra per-request HTTP headers for
	// ChatCompletion and StreamChatCompletion, derived from the request
	// context and body (e.g. conversation affinity headers). Nil results are
	// ignored.
	ChatRequestHeaders func(context.Context, *core.ChatRequest) http.Header
	// ResponsesRequestHeaders is ChatRequestHeaders for the native Responses
	// API endpoints (Responses and StreamResponses). Upstreams that require the
	// same identification or affinity headers on both dialects set it alongside
	// ChatRequestHeaders; leave it nil for upstreams that need none.
	ResponsesRequestHeaders func(context.Context, *core.ResponsesRequest) http.Header
	// NormalizeChatResponse rewrites the raw body of a buffered chat
	// completion before the typed decode, for upstreams whose response shape
	// the core types reject (e.g. Mistral's content chunk arrays). It returns
	// the body to decode; returning its input unchanged is a no-op.
	NormalizeChatResponse func([]byte) []byte
	// ForwardAllowedTools sends an allowed_tools tool_choice upstream
	// unchanged. Set it only for upstreams documented to honor the choice.
	// When unset, the declared tools are narrowed to the allowed subset
	// (core.NarrowToAllowedTools), so an upstream that ignores or rejects the
	// unknown choice type cannot call a tool outside it.
	ForwardAllowedTools bool
	// SanitizeMoonshotTools adapts tool parameter schemas to Moonshot Flavored
	// JSON Schema before forwarding Chat Completions and Responses requests.
	// When false, adaptation still activates automatically whenever BaseURL
	// targets a Moonshot or Kimi host (moonshot.ai, moonshot.cn, kimi.ai,
	// kimi.com).
	SanitizeMoonshotTools bool
}

// CompatibleProvider is the single transport engine for every
// OpenAI-compatible upstream. Provider packages must not hand-roll
// llmclient calls for OpenAI-shaped endpoints; they wrap this type in one
// of three ways, chosen by how much of the OpenAI surface the upstream
// actually implements:
//
//   - Embed *ChatCompatible for chat-centric upstreams (chat, models,
//     embeddings, passthrough; Responses translated via chat) — e.g.
//     xiaomi, zai, fireworks, deepseek.
//   - Embed *CompatibleProvider only when the upstream implements the
//     full surface, including audio, files, batches, and native response
//     lifecycle management — e.g. openrouter, azure.
//   - Compose an unexported *CompatibleProvider field and delegate the
//     supported methods explicitly when the upstream implements a partial
//     surface — e.g. groq (no passthrough), xai (no audio/passthrough),
//     ollama (native embeddings, no passthrough). Go embedding cannot
//     subtract methods, and an accidentally inherited method advertises a
//     capability the upstream lacks (the router discovers capabilities by
//     interface assertion).
//
// Provider quirks belong in CompatibleProviderConfig hooks (SetHeaders,
// AdaptChatRequest, ChatRequestHeaders, NormalizeChatResponse,
// RequestMutator), not in copies of the transport methods.
type CompatibleProvider struct {
	client *llmclient.Client
	// keys resolves the credential for each outbound request. Providers in this
	// package read it directly (see realtime.go) so a websocket dial picks up
	// the same rotation as the HTTP endpoints.
	keys *providers.Keyring
	// providerName names this provider in the values clients see — the
	// response's provider field, file objects, translation errors. It is the
	// configured instance name when the factory supplied one (so two
	// instances of one type stay distinguishable), the provider type
	// otherwise.
	providerName       string
	requestMutator     RequestMutator
	adaptChatRequest   func(*core.ChatRequest) (*core.ChatRequest, error)
	chatRequestHeaders func(context.Context, *core.ChatRequest) http.Header
	// responsesRequestHeaders mirrors chatRequestHeaders for the native
	// Responses API endpoints.
	responsesRequestHeaders     func(context.Context, *core.ResponsesRequest) http.Header
	normalizeChatResponse       func([]byte) []byte
	forwardAllowedTools         bool
	alwaysSanitizeMoonshotTools bool
	moonshotHostTools           atomic.Bool
}

func NewCompatibleProvider(apiKey string, opts providers.ProviderOptions, cfg CompatibleProviderConfig) *CompatibleProvider {
	p := &CompatibleProvider{
		keys:                        opts.Keyring(apiKey),
		providerName:                opts.ClientName(cfg.ProviderName),
		requestMutator:              cfg.RequestMutator,
		adaptChatRequest:            cfg.AdaptChatRequest,
		chatRequestHeaders:          cfg.ChatRequestHeaders,
		responsesRequestHeaders:     cfg.ResponsesRequestHeaders,
		normalizeChatResponse:       cfg.NormalizeChatResponse,
		forwardAllowedTools:         cfg.ForwardAllowedTools,
		alwaysSanitizeMoonshotTools: cfg.SanitizeMoonshotTools,
	}
	p.moonshotHostTools.Store(isMoonshotBaseURL(cfg.BaseURL))
	clientCfg := llmclient.Config{
		ProviderName:   opts.ClientName(cfg.ProviderName),
		BaseURL:        cfg.BaseURL,
		Retry:          opts.Resilience.Retry,
		Hooks:          opts.Hooks,
		CircuitBreaker: opts.Resilience.CircuitBreaker,
	}
	// Resolved per request, not captured: with several keys configured this is
	// what spreads successive calls across them.
	headerSetter := func(req *http.Request) {
		if cfg.SetHeaders == nil {
			return
		}
		key, pinned := req.Context().Value(pinnedKeyContextKey{}).(string)
		if !pinned {
			key = p.keys.NextForContext(req.Context())
		}
		cfg.SetHeaders(req, key)
	}
	// cfg wins over opts: a provider that sets one is doing it for a
	// transport-level concern of its own, such as request signing.
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = opts.HTTPClient
	}
	p.client = llmclient.NewWithOptionalHTTPClient(httpClient, clientCfg, headerSetter)
	return p
}

// pinnedKeyContextKey carries the API key a multi-request operation must keep
// using, so key rotation cannot split it across keys.
type pinnedKeyContextKey struct{}

// withPinnedKey returns a context whose requests all use the next API key.
func (p *CompatibleProvider) withPinnedKey(ctx context.Context) context.Context {
	return context.WithValue(ctx, pinnedKeyContextKey{}, p.keys.NextForContext(ctx))
}

func (p *CompatibleProvider) SetBaseURL(url string) {
	p.moonshotHostTools.Store(isMoonshotBaseURL(url))
	p.client.SetBaseURL(url)
}

func (p *CompatibleProvider) shouldSanitizeMoonshotTools() bool {
	return p.alwaysSanitizeMoonshotTools || p.moonshotHostTools.Load()
}

// ProviderName returns the name this provider reports to clients: the
// configured instance name when there is one, the provider type otherwise.
// Providers that translate the Responses API themselves pass it on, so their
// responses name the same instance the errors do.
func (p *CompatibleProvider) ProviderName() string {
	return p.providerName
}

// GetBaseURL returns the provider's current base URL. It reads from the client so
// it always reflects SetBaseURL overrides (used to derive the realtime websocket
// target without a separately retained, staleable copy).
func (p *CompatibleProvider) GetBaseURL() string {
	return p.client.BaseURL()
}

// HTTPClient returns the client the provider's requests go through, carrying
// its outbound proxy and the gateway's TLS trust.
func (p *CompatibleProvider) HTTPClient() *http.Client {
	return p.client.HTTPClient()
}

func (p *CompatibleProvider) SetRequestMutator(mutator RequestMutator) {
	p.requestMutator = mutator
}

func (p *CompatibleProvider) prepareRequest(req llmclient.Request) llmclient.Request {
	if p.requestMutator != nil {
		p.requestMutator(&req)
	}
	return req
}

func (p *CompatibleProvider) Do(ctx context.Context, req llmclient.Request, result any) error {
	return p.client.Do(ctx, p.prepareRequest(req), result)
}

func (p *CompatibleProvider) doModelRequest(ctx context.Context, req llmclient.Request, result any, responseModel *string) error {
	if err := p.Do(ctx, req, result); err != nil {
		return err
	}
	core.EnsureModel(responseModel, req.Model)
	return nil
}

func (p *CompatibleProvider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("chat request is required", nil)
	}
	adapted, err := p.adaptedChatRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	body, err := chatRequestBody(adapted)
	if err != nil {
		return nil, err
	}
	request := llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  "/chat/completions",
		Operation: llmclient.OperationChat,
		Model:     req.Model,
		Body:      body,
		Headers:   p.chatHeaders(ctx, adapted),
	}
	var resp core.ChatResponse
	if p.normalizeChatResponse == nil {
		err = p.Do(ctx, request, &resp)
	} else {
		err = p.doNormalizedChat(ctx, request, &resp)
	}
	if err != nil {
		return nil, err
	}
	core.EnsureModel(&resp.Model, req.Model)
	return &resp, nil
}

// doNormalizedChat sends a buffered chat request and decodes the response
// through the NormalizeChatResponse hook.
func (p *CompatibleProvider) doNormalizedChat(ctx context.Context, request llmclient.Request, resp *core.ChatResponse) error {
	var raw json.RawMessage
	if err := p.Do(ctx, request, &raw); err != nil {
		return err
	}
	if err := json.Unmarshal(p.normalizeChatResponse(raw), resp); err != nil {
		return core.NewProviderError(p.providerName, http.StatusBadGateway, "failed to decode chat completion response", err)
	}
	return nil
}

func (p *CompatibleProvider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("chat request is required", nil)
	}
	adapted, err := p.adaptedChatRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	streamReq := adapted.WithStreaming()
	body, err := chatRequestBody(streamReq)
	if err != nil {
		return nil, err
	}
	stream, err := p.client.DoStream(ctx, p.prepareRequest(llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  "/chat/completions",
		Operation: llmclient.OperationChat,
		Model:     req.Model,
		Body:      body,
		Headers:   p.chatHeaders(ctx, streamReq),
	}))
	if err != nil {
		return nil, err
	}
	// Chat SSE is relayed byte for byte: the chunk payloads are the upstream's
	// own, so the instance naming this package applies covers only the
	// provider field GoModel authors. An upstream that self-reports a
	// "provider" member in its chunks (OpenRouter-style) keeps its value.
	return providers.EnsureChatCompletionSSE(stream), nil
}

func (p *CompatibleProvider) adaptedChatRequest(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	if p.adaptChatRequest != nil {
		adapted, err := p.adaptWithinEffortCeiling(ctx, req)
		if err != nil {
			return nil, err
		}
		req = adapted
	}
	if !p.forwardAllowedTools {
		narrowed, err := narrowAllowedTools(req)
		if err != nil {
			return nil, err
		}
		req = narrowed
	}
	if p.shouldSanitizeMoonshotTools() && len(req.Tools) > 0 {
		if tools, changed := SanitizeMoonshotTools(req.Tools); changed {
			slog.Debug("sanitized tool schemas for Moonshot JSON Schema compatibility", "provider", p.providerName, "model", req.Model)
			copied := *req
			copied.Tools = tools
			req = &copied
		}
	}
	return req, nil
}

// adaptWithinEffortCeiling runs the provider's AdaptChatRequest hook, and
// keeps the reasoning effort the hook sends within the effort ceiling of the
// caller's policy: a hook that rounds the gateway's level up to one its model
// takes gets the request again with a lower effort (see
// providers.ChatWithinEffortCeiling). The hook runs once for a request under
// no ceiling or within it.
func (p *CompatibleProvider) adaptWithinEffortCeiling(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	adapted, err := p.adaptChatRequest(req)
	if err != nil {
		return nil, err
	}
	lowered := providers.ChatWithinEffortCeiling(ctx, req, func(candidate *core.ChatRequest) string {
		if candidate == req {
			return providers.SentEffort(adapted)
		}
		probe, err := p.adaptChatRequest(candidate)
		if err != nil {
			return ""
		}
		return providers.SentEffort(probe)
	})
	if lowered == req {
		return adapted, nil
	}
	return p.adaptChatRequest(lowered)
}

// narrowAllowedTools rewrites an allowed_tools tool_choice for an upstream not
// known to honor it, so it cannot widen the choice to every declared tool. It
// returns req itself when there is nothing to rewrite and a shallow copy
// otherwise.
func narrowAllowedTools(req *core.ChatRequest) (*core.ChatRequest, error) {
	if _, _, ok := core.AllowedToolsChoice(req.ToolChoice); !ok {
		return req, nil
	}
	tools, choice, err := core.NarrowToAllowedTools(req.Tools, req.ToolChoice)
	if err != nil {
		return nil, err
	}
	narrowed := *req
	narrowed.Tools = tools
	narrowed.ToolChoice = choice
	return &narrowed, nil
}

func (p *CompatibleProvider) chatHeaders(ctx context.Context, req *core.ChatRequest) http.Header {
	if p.chatRequestHeaders == nil {
		return nil
	}
	return p.chatRequestHeaders(ctx, req)
}

// responsesHeaders is chatHeaders for the native Responses API endpoints.
func (p *CompatibleProvider) responsesHeaders(ctx context.Context, req *core.ResponsesRequest) http.Header {
	if p.responsesRequestHeaders == nil {
		return nil
	}
	return p.responsesRequestHeaders(ctx, req)
}

// ListModels lists the models the server serves. A max_model_len an entry
// reports is kept on the model, where no response serializes it: only
// models.vllm_discovery_compat decides whether a listing advertises one.
func (p *CompatibleProvider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	return p.listModelsWithReportedLimit(ctx)
}

// ListModelsWithMaxModelLen lists models like ListModels but also reports the
// max_model_len field vLLM-style servers (vLLM, SGLang, llm-d) add to each
// entry as the model's context window: for a self-hosted server the running
// process is the only source that knows the real limit.
func (p *CompatibleProvider) ListModelsWithMaxModelLen(ctx context.Context) (*core.ModelsResponse, error) {
	resp, err := p.listModelsWithReportedLimit(ctx)
	if err != nil {
		return nil, err
	}
	for i := range resp.Data {
		model := &resp.Data[i]
		if model.MaxModelLen == nil || *model.MaxModelLen <= 0 {
			continue
		}
		if model.Metadata == nil {
			model.Metadata = &core.ModelMetadata{}
		}
		window := *model.MaxModelLen
		model.Metadata.ContextWindow = &window
	}
	return resp, nil
}

// listModelsWithReportedLimit fetches /models, keeping the max_model_len a
// vLLM-style server reports for an entry.
func (p *CompatibleProvider) listModelsWithReportedLimit(ctx context.Context) (*core.ModelsResponse, error) {
	var upstream struct {
		Object string `json:"object"`
		Data   []struct {
			core.Model
			MaxModelLen int `json:"max_model_len"`
		} `json:"data"`
	}
	if err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/models",
	}, &upstream); err != nil {
		return nil, core.MarkModelListingUnsupported(err)
	}
	resp := &core.ModelsResponse{Object: upstream.Object, Data: make([]core.Model, 0, len(upstream.Data))}
	for _, entry := range upstream.Data {
		model := entry.Model
		if entry.MaxModelLen > 0 {
			limit := entry.MaxModelLen
			model.MaxModelLen = &limit
		}
		resp.Data = append(resp.Data, model)
	}
	normalizeModelsResponse(resp)
	return resp, nil
}

func normalizeModelsResponse(resp *core.ModelsResponse) {
	if resp == nil {
		return
	}
	if strings.TrimSpace(resp.Object) == "" {
		resp.Object = "list"
	}
	for i := range resp.Data {
		if strings.TrimSpace(resp.Data[i].Object) == "" {
			resp.Data[i].Object = "model"
		}
	}
}

func (p *CompatibleProvider) adaptedResponsesRequest(req *core.ResponsesRequest, stripEncrypted bool) (*core.ResponsesRequest, error) {
	input, inputChanged, err := providers.SanitizeResponsesReasoningInput(req.Input, stripEncrypted, p.providerName)
	if err != nil {
		return nil, err
	}
	tools := req.Tools
	var toolsChanged bool
	if p.shouldSanitizeMoonshotTools() && len(tools) > 0 {
		if tools, toolsChanged = SanitizeMoonshotTools(tools); toolsChanged {
			slog.Debug("sanitized tool schemas for Moonshot JSON Schema compatibility", "provider", p.providerName, "model", req.Model)
		}
	}
	if !inputChanged && !toolsChanged {
		return req, nil
	}
	adapted := *req
	if inputChanged {
		adapted.Input = input
	}
	if toolsChanged {
		adapted.Tools = tools
	}
	return &adapted, nil
}

func (p *CompatibleProvider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("responses request is required", nil)
	}
	stripEncrypted := core.IsCrossProviderFailover(ctx)
	resp, err := p.responsesOnce(ctx, req, stripEncrypted)
	if err != nil && !stripEncrypted && providers.IsInvalidEncryptedContentError(err) && providers.InputHasEncryptedReasoning(req.Input) {
		slog.Debug("retrying responses request without unverifiable encrypted_content", "provider", p.providerName)
		resp, err = p.responsesOnce(core.WithIdempotencyKey(ctx, ""), req, true)
	}
	return resp, err
}

func (p *CompatibleProvider) responsesOnce(ctx context.Context, req *core.ResponsesRequest, stripEncrypted bool) (*core.ResponsesResponse, error) {
	adapted, err := p.adaptedResponsesRequest(req, stripEncrypted)
	if err != nil {
		return nil, err
	}
	var resp core.ResponsesResponse
	err = p.doModelRequest(ctx, llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  "/responses",
		Operation: llmclient.OperationChat,
		Model:     req.Model,
		Body:      adapted,
		Headers:   p.responsesHeaders(ctx, adapted),
	}, &resp, &resp.Model)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *CompatibleProvider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("responses request is required", nil)
	}
	stripEncrypted := core.IsCrossProviderFailover(ctx)
	stream, err := p.streamResponsesOnce(ctx, req, stripEncrypted)
	if err != nil && !stripEncrypted && providers.IsInvalidEncryptedContentError(err) && providers.InputHasEncryptedReasoning(req.Input) {
		slog.Debug("retrying responses request without unverifiable encrypted_content", "provider", p.providerName)
		stream, err = p.streamResponsesOnce(core.WithIdempotencyKey(ctx, ""), req, true)
	}
	return stream, err
}

func (p *CompatibleProvider) streamResponsesOnce(ctx context.Context, req *core.ResponsesRequest, stripEncrypted bool) (io.ReadCloser, error) {
	adapted, err := p.adaptedResponsesRequest(req, stripEncrypted)
	if err != nil {
		return nil, err
	}
	streamReq := adapted.WithStreaming()
	stream, err := p.client.DoStream(ctx, p.prepareRequest(llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  "/responses",
		Operation: llmclient.OperationChat,
		Model:     req.Model,
		Body:      streamReq,
		// The hook sees the streamed copy, as the chat path does, so a provider
		// deriving headers from the request identifies a streaming call.
		Headers: p.responsesHeaders(ctx, streamReq),
	}))
	if err != nil {
		return nil, err
	}
	return providers.EnsureResponsesDone(stream), nil
}

func (p *CompatibleProvider) GetResponse(ctx context.Context, id string, params core.ResponseRetrieveParams) (*core.ResponsesResponse, error) {
	var resp core.ResponsesResponse
	err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: responseRetrieveEndpoint(id, params),
	}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *CompatibleProvider) ListResponseInputItems(ctx context.Context, id string, params core.ResponseInputItemsParams) (*core.ResponseInputItemListResponse, error) {
	var resp core.ResponseInputItemListResponse
	err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: responseInputItemsEndpoint(id, params),
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Object == "" {
		resp.Object = "list"
	}
	return &resp, nil
}

func (p *CompatibleProvider) CancelResponse(ctx context.Context, id string) (*core.ResponsesResponse, error) {
	var resp core.ResponsesResponse
	err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodPost,
		Endpoint: "/responses/" + url.PathEscape(id) + "/cancel",
	}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *CompatibleProvider) DeleteResponse(ctx context.Context, id string) (*core.ResponseDeleteResponse, error) {
	var resp core.ResponseDeleteResponse
	err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodDelete,
		Endpoint: "/responses/" + url.PathEscape(id),
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Object == "" {
		resp.Object = "response"
	}
	return &resp, nil
}

func (p *CompatibleProvider) CountResponseInputTokens(ctx context.Context, req *core.ResponsesRequest) (*core.ResponseInputTokensResponse, error) {
	var resp core.ResponseInputTokensResponse
	err := p.doResponsesUtility(ctx, req, "responses input token request is required", "/responses/input_tokens", func(r *core.ResponsesRequest) any {
		return responseInputTokensRequestFromResponses(r)
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Object == "" {
		resp.Object = "response.input_tokens"
	}
	return &resp, nil
}

func (p *CompatibleProvider) CompactResponse(ctx context.Context, req *core.ResponsesRequest) (*core.ResponseCompactResponse, error) {
	var resp core.ResponseCompactResponse
	err := p.doResponsesUtility(ctx, req, "responses compact request is required", "/responses/compact", func(r *core.ResponsesRequest) any {
		return responseCompactRequestFromResponses(r)
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Object == "" {
		resp.Object = "response.compaction"
	}
	return &resp, nil
}

func (p *CompatibleProvider) doResponsesUtility(
	ctx context.Context,
	req *core.ResponsesRequest,
	requiredMessage, endpoint string,
	buildBody func(*core.ResponsesRequest) any,
	result any,
) error {
	if req == nil {
		return core.NewInvalidRequestError(requiredMessage, nil)
	}
	callOnce := func(callCtx context.Context, stripEncrypted bool) error {
		adapted, err := p.adaptedResponsesRequest(req, stripEncrypted)
		if err != nil {
			return err
		}
		return p.Do(callCtx, llmclient.Request{
			Method:   http.MethodPost,
			Endpoint: endpoint,
			Body:     buildBody(adapted),
		}, result)
	}
	stripEncrypted := core.IsCrossProviderFailover(ctx)
	err := callOnce(ctx, stripEncrypted)
	if err != nil && !stripEncrypted && providers.IsInvalidEncryptedContentError(err) && providers.InputHasEncryptedReasoning(req.Input) {
		slog.Debug("retrying responses utility request without unverifiable encrypted_content", "provider", p.providerName, "endpoint", endpoint)
		err = callOnce(core.WithIdempotencyKey(ctx, ""), true)
	}
	return err
}

func responseInputTokensRequestFromResponses(req *core.ResponsesRequest) *core.ResponseInputTokensRequest {
	utility := req.InputTokensRequest()
	if utility != nil {
		// The provider field is a gateway routing hint, never forwarded upstream.
		utility.Provider = ""
	}
	return utility
}

func responseCompactRequestFromResponses(req *core.ResponsesRequest) *core.ResponseCompactRequest {
	compact := req.CompactRequest()
	if compact != nil {
		compact.Provider = ""
	}
	return compact
}

func (p *CompatibleProvider) Embeddings(ctx context.Context, req *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("embedding request is required", nil)
	}
	var resp core.EmbeddingResponse
	err := p.doModelRequest(ctx, llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  "/embeddings",
		Operation: llmclient.OperationEmbeddings,
		Model:     req.Model,
		Body:      req,
	}, &resp, &resp.Model)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (p *CompatibleProvider) Passthrough(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("passthrough request is required", nil)
	}

	resp, err := p.client.DoPassthrough(ctx, p.prepareRequest(llmclient.Request{
		Method:          req.Method,
		Endpoint:        providers.PassthroughEndpoint(req.Endpoint),
		Operation:       req.Operation,
		Model:           req.Model,
		Stream:          req.Stream,
		StreamUncertain: req.StreamUncertain,
		RawBodyReader:   req.Body,
		RawBodyLength:   req.ContentLength,
		Headers:         req.Headers,
	}))
	if err != nil {
		return nil, err
	}

	return &core.PassthroughResponse{
		StatusCode: resp.StatusCode,
		Headers:    providers.CloneHTTPHeaders(resp.Header),
		Body:       resp.Body,
	}, nil
}

func (p *CompatibleProvider) CreateBatch(ctx context.Context, req *core.BatchRequest) (*core.BatchResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("batch request is required", nil)
	}
	// The OpenAI batch API only accepts file-backed input. Inline requests (the
	// gateway extension used by the Anthropic Message Batches dialect) are
	// materialized into a JSONL input file first, so inline batches route to
	// OpenAI-compatible providers the same as everywhere else. The file has the
	// same lifecycle as a caller-uploaded batch input file.
	uploadedInputFileID := ""
	if req.InputFileID == "" && len(req.Requests) > 0 {
		fileID, err := p.uploadInlineBatchInput(ctx, req.Requests)
		if err != nil {
			return nil, err
		}
		uploadedInputFileID = fileID
		fileBacked := *req
		fileBacked.InputFileID = fileID
		fileBacked.Requests = nil
		req = &fileBacked
	}
	var resp core.BatchResponse
	err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodPost,
		Endpoint: "/batches",
		Body:     req,
	}, &resp)
	if err != nil {
		// Best-effort cleanup: the gateway created the input file, so a failed
		// batch creation must not leave the caller's request content orphaned
		// on the provider.
		if uploadedInputFileID != "" {
			if _, cleanupErr := p.DeleteFile(ctx, uploadedInputFileID); cleanupErr != nil {
				slog.Warn("failed to clean up inline batch input file after batch create failure",
					"provider", p.providerName, "file_id", uploadedInputFileID, "error", cleanupErr)
			}
		}
		return nil, err
	}
	providers.EnsureProviderBatchID(&resp)
	return &resp, nil
}

// uploadInlineBatchInput renders inline batch items as the OpenAI batch input
// JSONL and uploads it with purpose "batch".
func (p *CompatibleProvider) uploadInlineBatchInput(ctx context.Context, items []core.BatchRequestItem) (string, error) {
	var buf bytes.Buffer
	for i, item := range items {
		line, err := json.Marshal(item)
		if err != nil {
			return "", core.NewInvalidRequestError(fmt.Sprintf("requests[%d]: %v", i, err), err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	file, err := p.CreateFile(ctx, &core.FileCreateRequest{
		Purpose:  "batch",
		Filename: "inline-batch-input.jsonl",
		Content:  buf.Bytes(),
	})
	if err != nil {
		return "", err
	}
	if file == nil || file.ID == "" {
		return "", core.NewProviderError(p.providerName, http.StatusBadGateway, "batch input file upload returned no file id", nil)
	}
	return file.ID, nil
}

func (p *CompatibleProvider) GetBatch(ctx context.Context, id string) (*core.BatchResponse, error) {
	var resp core.BatchResponse
	err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/batches/" + url.PathEscape(id),
	}, &resp)
	if err != nil {
		return nil, err
	}
	providers.EnsureProviderBatchID(&resp)
	return &resp, nil
}

func (p *CompatibleProvider) ListBatches(ctx context.Context, limit int, after string) (*core.BatchListResponse, error) {
	endpoint := providers.PaginatedEndpoint("/batches", limit, "after", after)

	var resp core.BatchListResponse
	err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: endpoint,
	}, &resp)
	if err != nil {
		return nil, err
	}
	providers.EnsureProviderBatchIDs(&resp)
	return &resp, nil
}

func (p *CompatibleProvider) CancelBatch(ctx context.Context, id string) (*core.BatchResponse, error) {
	var resp core.BatchResponse
	err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodPost,
		Endpoint: "/batches/" + url.PathEscape(id) + "/cancel",
	}, &resp)
	if err != nil {
		return nil, err
	}
	providers.EnsureProviderBatchID(&resp)
	return &resp, nil
}

func (p *CompatibleProvider) GetBatchResults(ctx context.Context, id string) (*core.BatchResultsResponse, error) {
	return providers.FetchBatchResultsFromOutputFileWithPreparer(ctx, p.client, p.providerName, id, p.prepareRequest)
}

func (p *CompatibleProvider) CreateFile(ctx context.Context, req *core.FileCreateRequest) (*core.FileObject, error) {
	resp, err := providers.CreateOpenAICompatibleFileWithPreparer(ctx, p.client, req, p.prepareRequest)
	if err != nil {
		return nil, err
	}
	resp.Provider = p.providerName
	return resp, nil
}

func (p *CompatibleProvider) ListFiles(ctx context.Context, purpose string, limit int, after string) (*core.FileListResponse, error) {
	resp, err := providers.ListOpenAICompatibleFilesWithPreparer(ctx, p.client, purpose, limit, after, p.prepareRequest)
	if err != nil {
		return nil, err
	}
	for i := range resp.Data {
		resp.Data[i].Provider = p.providerName
	}
	return resp, nil
}

func (p *CompatibleProvider) GetFile(ctx context.Context, id string) (*core.FileObject, error) {
	resp, err := providers.GetOpenAICompatibleFileWithPreparer(ctx, p.client, id, p.prepareRequest)
	if err != nil {
		return nil, err
	}
	resp.Provider = p.providerName
	return resp, nil
}

func (p *CompatibleProvider) DeleteFile(ctx context.Context, id string) (*core.FileDeleteResponse, error) {
	return providers.DeleteOpenAICompatibleFileWithPreparer(ctx, p.client, id, p.prepareRequest)
}

func (p *CompatibleProvider) GetFileContent(ctx context.Context, id string) (*core.FileContentResponse, error) {
	return providers.GetOpenAICompatibleFileContentWithPreparer(ctx, p.client, id, p.prepareRequest)
}

func responseRetrieveEndpoint(id string, params core.ResponseRetrieveParams) string {
	values := url.Values{}
	for _, include := range params.Include {
		if include != "" {
			values.Add("include[]", include)
		}
	}
	if params.IncludeObfuscation != nil {
		values.Set("include_obfuscation", strconv.FormatBool(*params.IncludeObfuscation))
	}
	if params.StartingAfter != nil {
		values.Set("starting_after", strconv.Itoa(*params.StartingAfter))
	}
	endpoint := "/responses/" + url.PathEscape(id)
	if encoded := values.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	return endpoint
}

func responseInputItemsEndpoint(id string, params core.ResponseInputItemsParams) string {
	values := url.Values{}
	for _, include := range params.Include {
		if include != "" {
			values.Add("include[]", include)
		}
	}
	if params.After != "" {
		values.Set("after", params.After)
	}
	if params.Limit > 0 {
		values.Set("limit", strconv.Itoa(params.Limit))
	}
	if params.Order != "" {
		values.Set("order", params.Order)
	}
	endpoint := "/responses/" + url.PathEscape(id) + "/input_items"
	if encoded := values.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	return endpoint
}
