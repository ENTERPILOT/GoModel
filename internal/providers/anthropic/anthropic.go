// Package anthropic provides Anthropic API integration for the LLM gateway.
package anthropic

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/workloadidentity"
	"github.com/enterpilot/gomodel/internal/streaming"
)

// Registration provides factory registration for the Anthropic provider.
var Registration = providers.Registration{
	Type:                        "anthropic",
	New:                         New,
	PassthroughSemanticEnricher: passthroughSemanticEnricher,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL:   defaultBaseURL,
		WorkloadIdentity: workloadidentity.JWTBearer,
	},
}

const (
	defaultBaseURL      = "https://api.anthropic.com/v1"
	anthropicAPIVersion = "2023-06-01"

	// oauthTokenPrefix identifies Claude subscription OAuth tokens (created
	// with `claude setup-token`). Anthropic only authorizes these credentials
	// for Claude Code-shaped traffic; they authenticate with a Bearer header
	// plus the oauth beta instead of x-api-key.
	oauthTokenPrefix = "sk-ant-oat" //nolint:gosec // G101: token prefix used for detection, not a credential.
	oauthBetaFlag    = "oauth-2025-04-20"

	anthropicBetaHeader = "anthropic-beta"
)

func isOAuthToken(key string) bool {
	return strings.HasPrefix(key, oauthTokenPrefix)
}

var allowedAnthropicImageMediaTypes = map[string]struct{}{
	"image/jpeg": {},
	"image/png":  {},
	"image/gif":  {},
	"image/webp": {},
}

// Provider implements the core.Provider interface for Anthropic
type Provider struct {
	client *llmclient.Client
	keys   *providers.Keyring
	// requestHeaders optionally adds per-request headers to every outbound
	// call; providers that reuse the Anthropic dialect behind another
	// upstream (OpenCode Go) use it for their identification headers.
	requestHeaders func(context.Context) http.Header
	// providerName names this provider in the values clients see, such as the
	// provider field on streamed events: the configured instance name when the
	// factory supplied one, the provider type otherwise.
	providerName string

	batchEndpointsMu sync.RWMutex
	// batchResultEndpoints keeps endpoint hints by provider batch id and custom_id.
	// Used only to shape native batch result items (e.g., /v1/responses vs /v1/chat/completions).
	batchResultEndpoints map[string]map[string]string
}

// New creates a new Anthropic provider.
func New(providerCfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	p := &Provider{
		keys:                 opts.Keyring(providerCfg.APIKey),
		batchResultEndpoints: make(map[string]map[string]string),
		providerName:         opts.ClientName("anthropic"),
	}
	clientCfg := llmclient.Config{
		ProviderName:   p.providerName,
		BaseURL:        providers.ResolveBaseURL(providerCfg.BaseURL, defaultBaseURL),
		Retry:          opts.Resilience.Retry,
		Hooks:          opts.Hooks,
		CircuitBreaker: opts.Resilience.CircuitBreaker,
	}
	p.client = llmclient.NewWithOptionalHTTPClient(opts.HTTPClient, clientCfg, p.setHeaders)
	return p
}

// GetBaseURL returns the provider's current API base URL.
func (p *Provider) GetBaseURL() string {
	return p.client.BaseURL()
}

// responseProviderName names this provider in the values clients see: the
// configured instance name when the factory supplied one, the provider type
// otherwise.
func (p *Provider) responseProviderName() string {
	if p.providerName != "" {
		return p.providerName
	}
	return "anthropic"
}

// SetBaseURL allows configuring a custom base URL for the provider
func (p *Provider) SetBaseURL(url string) {
	p.client.SetBaseURL(url)
}

// SetRequestHeaders installs a hook whose headers are added to every outbound
// request after the standard auth and version headers.
func (p *Provider) SetRequestHeaders(fn func(context.Context) http.Header) {
	p.requestHeaders = fn
}

func cloneBatchResultEndpoints(endpoints map[string]string) map[string]string {
	if len(endpoints) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(endpoints))
	for customID, endpoint := range endpoints {
		customID = strings.TrimSpace(customID)
		endpoint = strings.TrimSpace(endpoint)
		if customID == "" || endpoint == "" {
			continue
		}
		cloned[customID] = endpoint
	}
	if len(cloned) == 0 {
		return nil
	}
	return cloned
}

func (p *Provider) setBatchResultEndpoints(batchID string, endpoints map[string]string) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" || len(endpoints) == 0 {
		return
	}
	cloned := cloneBatchResultEndpoints(endpoints)
	if len(cloned) == 0 {
		return
	}
	p.batchEndpointsMu.Lock()
	if p.batchResultEndpoints == nil {
		p.batchResultEndpoints = make(map[string]map[string]string)
	}
	p.batchResultEndpoints[batchID] = cloned
	p.batchEndpointsMu.Unlock()
}

func (p *Provider) clearBatchResultEndpoints(batchID string) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return
	}
	p.batchEndpointsMu.Lock()
	if p.batchResultEndpoints != nil {
		delete(p.batchResultEndpoints, batchID)
	}
	p.batchEndpointsMu.Unlock()
}

func (p *Provider) getBatchResultEndpoints(batchID string) map[string]string {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return nil
	}
	p.batchEndpointsMu.RLock()
	defer p.batchEndpointsMu.RUnlock()
	endpoints, ok := p.batchResultEndpoints[batchID]
	if !ok || len(endpoints) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(endpoints))
	maps.Copy(cloned, endpoints)
	return cloned
}

// pinnedKeyContextKey carries a credential selected before the header hook
// runs. Passthrough pins its key so header adaptation (the oauth beta merge)
// and the auth header always describe the same credential, even when the
// keyring mixes OAuth tokens and API keys.
type pinnedKeyContextKey struct{}

func withPinnedKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, pinnedKeyContextKey{}, key)
}

// setHeaders sets the required headers for Anthropic API requests. It runs once
// per outbound request; identified sessions resolve to a stable key.
func (p *Provider) setHeaders(req *http.Request) {
	key, pinned := req.Context().Value(pinnedKeyContextKey{}).(string)
	if !pinned {
		key = p.keys.NextForContext(req.Context())
	}
	switch {
	case p.keys.Federated():
		// Workload identity tokens share the subscription-token prefix but
		// authenticate as a service account: Bearer alone, no oauth beta.
		req.Header.Set("Authorization", "Bearer "+key)
	case isOAuthToken(key):
		req.Header.Set("Authorization", "Bearer "+key)
		// Nothing merges this flag back on the typed path: the plugin header
		// merge in llmclient runs after this hook, so it denies anthropic-beta
		// outright (core.IsPluginUpstreamHeaderDenied). Keep the two in step; a
		// plugin that replaced the header would drop the flag.
		req.Header.Set(anthropicBetaHeader, oauthBetaFlag)
	default:
		req.Header.Set("x-api-key", key)
	}
	req.Header.Set("anthropic-version", anthropicAPIVersion)

	// Forward request ID if present in context
	if requestID := core.GetRequestID(req.Context()); requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}

	if p.requestHeaders != nil {
		for name, values := range p.requestHeaders(req.Context()) {
			req.Header.Del(name)
			for _, value := range values {
				req.Header.Add(name, value)
			}
		}
	}
}

// ensureOAuthBeta returns headers with the oauth beta flag merged into a
// client-supplied anthropic-beta value. Forwarded headers override the ones set
// by setHeaders, so a client that sends its own beta list would otherwise drop
// the oauth flag subscription tokens require. Headers without an anthropic-beta
// entry are returned unchanged: setHeaders' value survives in that case.
//
// Only client headers reach this merge: plugins cannot set anthropic-beta (see
// core.IsPluginUpstreamHeaderDenied), and the typed path has no equivalent
// of this function, so the denial in the shared merge is what protects the flag
// there.
func ensureOAuthBeta(headers http.Header) http.Header {
	for name, values := range headers {
		if !strings.EqualFold(strings.TrimSpace(name), anthropicBetaHeader) {
			continue
		}
		for _, value := range values {
			for flag := range strings.SplitSeq(value, ",") {
				if strings.TrimSpace(flag) == oauthBetaFlag {
					return headers
				}
			}
		}
		merged := make(http.Header, len(headers))
		maps.Copy(merged, headers)
		merged[name] = append(append([]string{}, values...), oauthBetaFlag)
		return merged
	}
	return headers
}

// Passthrough forwards an opaque Anthropic-native request without typed translation.
func (p *Provider) Passthrough(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("passthrough request is required", nil)
	}

	// Select the credential once and pin it for setHeaders, so the beta
	// merge below and the auth header are always based on the same key.
	key := p.keys.NextForContext(ctx)
	ctx = withPinnedKey(ctx, key)
	headers := req.Headers
	if isOAuthToken(key) && !p.keys.Federated() {
		headers = ensureOAuthBeta(headers)
	}

	resp, err := p.client.DoPassthrough(ctx, llmclient.Request{
		Method:          req.Method,
		Endpoint:        providers.PassthroughEndpoint(req.Endpoint),
		Operation:       req.Operation,
		Model:           req.Model,
		Stream:          req.Stream,
		StreamUncertain: req.StreamUncertain,
		RawBodyReader:   req.Body,
		Headers:         headers,
	})
	if err != nil {
		return nil, err
	}

	return &core.PassthroughResponse{
		StatusCode: resp.StatusCode,
		Headers:    providers.CloneHTTPHeaders(resp.Header),
		Body:       resp.Body,
	}, nil
}

var adaptiveThinkingPrefixes = []string{
	"claude-fable-5",
	"claude-mythos-5",
	"claude-opus-5",
	"claude-sonnet-5",
	"claude-haiku-5-5",
	"claude-opus-4-8",
	"claude-opus-4-7",
	"claude-opus-4-6",
	"claude-sonnet-4-6",
}

func isAdaptiveThinkingModel(model string) bool {
	return matchesModelPrefix(model, adaptiveThinkingPrefixes)
}

// samplingRejectedPrefixes lists the model families that removed the
// temperature and top_p sampling parameters. Anthropic rejects a request that
// carries either of them with a 400 ("`temperature` is deprecated for this
// model"), regardless of the value, so GoModel drops them instead of failing.
var samplingRejectedPrefixes = []string{
	"claude-fable-5",
	"claude-mythos-5",
	"claude-opus-5",
	"claude-sonnet-5",
	"claude-haiku-5-5",
	"claude-opus-4-8",
	"claude-opus-4-7",
}

func rejectsSamplingParameters(model string) bool {
	return matchesModelPrefix(model, samplingRejectedPrefixes)
}

// forcedToolChoiceRejectedPrefixes lists the models that no longer accept
// tool_choice type "any" or "tool" (only "auto" and "none" remain). Fable 5.1
// introduced the restriction; Fable 5.2, Opus 5.5 and Sonnet 5.5 kept it.
// Fable 5, Opus 5 and Haiku 5.5 still honor forced tool use.
var forcedToolChoiceRejectedPrefixes = []string{
	"claude-fable-5-1",
	"claude-fable-5-2",
	"claude-mythos-5-1",
	"claude-mythos-5-2",
	"claude-opus-5-5",
	"claude-sonnet-5-5",
}

func rejectsForcedToolChoice(model string) bool {
	return matchesModelPrefix(model, forcedToolChoiceRejectedPrefixes)
}

// defaultThinkingPrefixes lists the model families that think when a request
// omits thinking and accept thinking {"type": "disabled"} to stop it.
// disabledThinkingRejectedPrefixes lists the point releases those prefixes
// would also match that reject "disabled": Opus 5.5 always thinks, and Sonnet
// 5.5 does not think unless asked. alwaysThinkingPrefixes lists the models
// that cannot stop thinking at all; the least they can do is effort "low".
// Every other model gets no thinking block, which is off for models that can
// turn it off and never risks a rejection.
var (
	defaultThinkingPrefixes = []string{
		"claude-opus-5",
		"claude-sonnet-5",
		"claude-haiku-5-5",
	}
	disabledThinkingRejectedPrefixes = []string{
		"claude-opus-5-5",
		"claude-sonnet-5-5",
	}
	alwaysThinkingPrefixes = []string{
		"claude-fable-5",
		"claude-mythos-5",
		"claude-opus-5-5",
	}
)

// thinksByDefault reports whether model needs thinking {"type": "disabled"}
// to answer without thinking.
func thinksByDefault(model string) bool {
	return matchesModelPrefix(model, defaultThinkingPrefixes) && !matchesModelPrefix(model, disabledThinkingRejectedPrefixes)
}

// AlwaysThinks reports whether model thinks on every request and rejects
// thinking {"type": "disabled"}.
func AlwaysThinks(model string) bool {
	return matchesModelPrefix(model, alwaysThinkingPrefixes)
}

// matchesModelPrefix reports whether model is one of the prefixes exactly or
// extends one past a dash, which covers dated snapshots ("claude-opus-4-8-20260301")
// and point releases ("claude-fable-5" matches "claude-fable-5-1"). The trailing
// dash keeps "claude-opus-4-6" from matching "claude-opus-4-65".
func matchesModelPrefix(model string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if model == prefix || strings.HasPrefix(model, prefix+"-") {
			return true
		}
	}
	return false
}

// xhighRejectedPrefixes lists the adaptive-thinking models that take effort
// "max" but not "xhigh", the level Opus 4.7 added: Anthropic answers them
// with a 400 ("This model does not support effort level 'xhigh'").
var xhighRejectedPrefixes = []string{
	"claude-opus-4-6",
	"claude-sonnet-4-6",
}

// SupportedEffort returns the effort model is sent for effort: "xhigh"
// becomes "high", the next level down, on a model that rejects it. Every
// other effort, in any spelling, is returned as it is.
func SupportedEffort(model, effort string) string {
	if strings.EqualFold(strings.TrimSpace(effort), "xhigh") && matchesModelPrefix(model, xhighRejectedPrefixes) {
		return "high"
	}
	return effort
}

// normalizeEffort maps effort to the values Anthropic's adaptive thinking
// accepts: "low", "medium", "high", "xhigh", and "max". Opus 4.8 introduced the
// "xhigh" and "max" levels for deeper reasoning. Any unsupported value is
// downgraded to "low" and logged via slog.Warn.
func normalizeEffort(effort string) string {
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
		return effort
	default:
		slog.Warn("invalid reasoning effort, defaulting to 'low'", "effort", effort)
		return "low"
	}
}

// ListModels retrieves the list of available models from Anthropic's /v1/models endpoint
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var anthropicResp anthropicModelsResponse
	err := p.client.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/models?limit=1000",
	}, &anthropicResp)
	if err != nil {
		return nil, err
	}

	// Convert to core.Model format
	models := make([]core.Model, 0, len(anthropicResp.Data))
	for _, m := range anthropicResp.Data {
		created := parseCreatedAt(m.CreatedAt)
		models = append(models, core.Model{
			ID:       m.ID,
			Object:   "model",
			OwnedBy:  "anthropic",
			Created:  created,
			Metadata: m.metadata(),
		})
	}

	return &core.ModelsResponse{
		Object: "list",
		Data:   models,
	}, nil
}

// parseCreatedAt parses an RFC3339 timestamp string to Unix timestamp
func parseCreatedAt(createdAt string) int64 {
	t, err := time.Parse(time.RFC3339, createdAt)
	if err != nil {
		return time.Now().Unix()
	}
	return t.Unix()
}

// extractTextContent returns the text content from the response.
// When thinking blocks are present, only text blocks after the last thinking block
// are included (earlier text blocks are typically empty preambles).
// When no thinking blocks are present, all text blocks are concatenated.
func extractTextContent(blocks []anthropicContent) string {
	lastThinkingIdx := -1
	for i, b := range blocks {
		if b.Type == "thinking" {
			lastThinkingIdx = i
		}
	}

	var sb strings.Builder
	for i, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			if lastThinkingIdx >= 0 && i < lastThinkingIdx {
				continue // skip text blocks before thinking
			}
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// extractThinkingContent returns the concatenated thinking text from all "thinking" content blocks.
func extractThinkingContent(blocks []anthropicContent) string {
	var sb strings.Builder
	for _, b := range blocks {
		if b.Type == "thinking" && b.Thinking != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(b.Thinking)
		}
	}
	return sb.String()
}

// extractToolCalls maps Anthropic "tool_use" content blocks to OpenAI-compatible tool calls.
func extractToolCalls(blocks []anthropicContent) []core.ToolCall {
	out := make([]core.ToolCall, 0)
	for _, b := range blocks {
		if b.Type != "tool_use" || b.Name == "" {
			continue
		}

		arguments := "{}"
		if len(b.Input) > 0 {
			var parsed any
			if err := decodeJSONUseNumber(b.Input, &parsed); err == nil {
				if canonical, err := json.Marshal(parsed); err == nil {
					arguments = string(canonical)
				}
			} else {
				trimmed := strings.TrimSpace(string(b.Input))
				if trimmed != "" {
					arguments = trimmed
				}
			}
		}

		out = append(out, core.ToolCall{
			ID:   b.ID,
			Type: "function",
			Function: core.FunctionCall{
				Name:      b.Name,
				Arguments: arguments,
			},
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// buildAnthropicRawUsage extracts token details from anthropicUsage into a RawData map.
func buildAnthropicRawUsage(u anthropicUsage) map[string]any {
	raw := make(map[string]any)
	if u.CacheCreationInputTokens > 0 {
		raw["cache_creation_input_tokens"] = u.CacheCreationInputTokens
	}
	if u.CacheReadInputTokens > 0 {
		raw["cache_read_input_tokens"] = u.CacheReadInputTokens
	}
	addAnthropicCacheCreationDetails(raw, u.CacheCreation)
	if u.OutputTokensDetails.ThinkingTokens > 0 {
		raw["completion_reasoning_tokens"] = u.OutputTokensDetails.ThinkingTokens
	}
	if len(raw) == 0 {
		return nil
	}
	return raw
}

func addAnthropicUsagePayloadDetails(payload map[string]any, usage *anthropicUsage, outputDetailsKey string) {
	if usage.CacheReadInputTokens > 0 {
		payload["cache_read_input_tokens"] = usage.CacheReadInputTokens
	}
	if usage.CacheCreationInputTokens > 0 {
		payload["cache_creation_input_tokens"] = usage.CacheCreationInputTokens
	}
	addAnthropicCacheCreationDetails(payload, usage.CacheCreation)
	if usage.OutputTokensDetails.ThinkingTokens > 0 {
		payload[outputDetailsKey] = map[string]any{
			"reasoning_tokens": usage.OutputTokensDetails.ThinkingTokens,
		}
	}
}

// addAnthropicCacheCreationDetails records the cache-write TTL split under
// the flattened keys the stream usage observer derives from usage.cache_creation,
// so 1-hour writes are priced at their own rate.
func addAnthropicCacheCreationDetails(dst map[string]any, c anthropicCacheCreation) {
	if c.Ephemeral5mInputTokens > 0 {
		dst["cache_creation_ephemeral_5m_input_tokens"] = c.Ephemeral5mInputTokens
	}
	if c.Ephemeral1hInputTokens > 0 {
		dst["cache_creation_ephemeral_1h_input_tokens"] = c.Ephemeral1hInputTokens
	}
}

func malformedAnthropicStreamError(err error) error {
	return core.NewProviderError("anthropic", http.StatusBadGateway, "failed to decode anthropic stream event: "+err.Error(), err)
}

// anthropicStreamEventError converts an "error" event, which Anthropic sends
// inside a 200 stream (e.g. overloaded_error), into a gateway error.
func anthropicStreamEventError(provider string, upstream *anthropicError) *core.GatewayError {
	message, code := "anthropic stream failed", "provider_error"
	if upstream != nil {
		if upstream.Message != "" {
			message = upstream.Message
		}
		if upstream.Type != "" {
			code = upstream.Type
		}
	}
	return core.NewProviderError(provider, http.StatusBadGateway, message, nil).WithCode(code)
}

func consumeAnthropicSSELine(p []byte, line []byte, body io.ReadCloser, buffer *streaming.StreamBuffer, convert func(*anthropicStreamEvent) string) (n int, handled bool, err error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || bytes.HasPrefix(line, []byte("event:")) {
		return 0, false, nil
	}
	if !bytes.HasPrefix(line, []byte("data:")) {
		return 0, false, nil
	}

	data := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))

	var event anthropicStreamEvent
	if err := json.Unmarshal(data, &event); err != nil {
		_ = body.Close() //nolint:errcheck
		return 0, false, malformedAnthropicStreamError(err)
	}

	chunk := convert(&event)
	if chunk == "" {
		return 0, false, nil
	}

	buffer.AppendString(chunk)
	return buffer.Read(p), true, nil
}

func mergeAnthropicUsage(dst *anthropicUsage, src *anthropicUsage) bool {
	if dst == nil || src == nil {
		return false
	}

	merged := false
	if src.InputTokens != 0 {
		dst.InputTokens = src.InputTokens
		merged = true
	}
	if src.OutputTokens != 0 {
		dst.OutputTokens = src.OutputTokens
		merged = true
	}
	if src.CacheCreationInputTokens != 0 {
		dst.CacheCreationInputTokens = src.CacheCreationInputTokens
		merged = true
	}
	if src.CacheReadInputTokens != 0 {
		dst.CacheReadInputTokens = src.CacheReadInputTokens
		merged = true
	}
	if src.CacheCreation != (anthropicCacheCreation{}) {
		dst.CacheCreation = src.CacheCreation
		merged = true
	}
	if src.OutputTokensDetails.ThinkingTokens != 0 {
		dst.OutputTokensDetails.ThinkingTokens = src.OutputTokensDetails.ThinkingTokens
		merged = true
	}

	return merged
}

func decodeJSONUseNumber(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return err
	}
	return nil
}

func extractInitialToolArguments(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}

	trimmed := strings.TrimSpace(string(input))
	if trimmed == "" || trimmed == "null" {
		return ""
	}

	var parsed any
	if err := decodeJSONUseNumber(input, &parsed); err != nil {
		return trimmed
	}

	canonical, err := json.Marshal(parsed)
	if err != nil {
		return trimmed
	}

	return string(canonical)
}

func normalizeAnthropicStopReason(stopReason string) string {
	switch stopReason {
	case "tool_use":
		return "tool_calls"
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "refusal":
		// Anthropic's safety classifiers stopped the turn; OpenAI's
		// finish_reason for filtered output is "content_filter".
		return "content_filter"
	default:
		return stopReason
	}
}

// Embeddings returns an error because Anthropic does not natively support embeddings.
// Voyage AI (Anthropic's recommended embedding provider) may be added in the future.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("anthropic does not support embeddings — consider using Voyage AI", nil)
}

// metadata keeps what Anthropic's listing says about a model: its display
// name, context window (max_input_tokens), output limit (max_tokens) and the
// supported flags of its capabilities, under the catalog's capability keys.
func (m anthropicModelInfo) metadata() *core.ModelMetadata {
	modes := []string{"chat"}
	metadata := &core.ModelMetadata{
		DisplayName: strings.TrimSpace(m.DisplayName),
		Modes:       modes,
		Categories:  core.CategoriesForModes(modes),
	}
	if m.MaxInputTokens > 0 {
		metadata.ContextWindow = new(m.MaxInputTokens)
	}
	if m.MaxTokens > 0 {
		metadata.MaxOutputTokens = new(m.MaxTokens)
	}
	for name, capability := range m.Capabilities {
		if capability.Supported == nil {
			continue
		}
		metadata.Capabilities = providers.SetCapability(metadata.Capabilities, name, *capability.Supported)
	}
	return metadata
}
