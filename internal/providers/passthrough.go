package providers

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

// PassthroughEndpoint normalizes a provider-relative passthrough endpoint into
// an absolute path fragment suitable for baseURL + endpoint request building.
func PassthroughEndpoint(endpoint string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return "/"
	}
	if strings.HasPrefix(endpoint, "/") {
		return endpoint
	}
	return "/" + endpoint
}

// PassthroughBaseURL strips a trailing "/v1" from a configured base URL, so a
// provider can address both the OpenAI-compatible surface under /v1 and the
// server's own root paths from one configured value.
func PassthroughBaseURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if before, ok := strings.CutSuffix(trimmed, "/v1"); ok {
		return before
	}
	return trimmed
}

// UsesV1PassthroughBase reports whether a passthrough endpoint belongs to the
// upstream's OpenAI-compatible /v1 surface rather than its root paths.
// v1Prefixes is the server's own list, since each one exposes a different set.
//
// An endpoint that already starts with "/v1/" is addressed as given. The query
// string is removed before matching: the server appends the request's raw
// query to the endpoint (see passthrough_execution_helpers.go), so classifying
// on the unsplit value would miss every request that carries one.
func UsesV1PassthroughBase(endpoint string, v1Prefixes []string) bool {
	endpoint = PassthroughEndpoint(endpoint)
	endpoint, _, _ = strings.Cut(endpoint, "?")
	if strings.HasPrefix(endpoint, "/v1/") {
		return false
	}
	for _, prefix := range v1Prefixes {
		if endpoint == prefix || strings.HasPrefix(endpoint, prefix+"/") {
			return true
		}
	}
	return false
}

// CloneHTTPHeaders returns a detached copy of an http.Header map.
func CloneHTTPHeaders(src http.Header) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string][]string, len(src))
	for key, values := range src {
		cloned := make([]string, len(values))
		copy(cloned, values)
		dst[key] = cloned
	}
	return dst
}

// ForwardPassthrough sends an opaque passthrough request to endpoint through
// client and returns the upstream response as it arrived, whatever its status.
// The caller resolves endpoint, since each upstream maps paths its own way.
func ForwardPassthrough(ctx context.Context, client *llmclient.Client, endpoint string, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	resp, err := client.DoPassthrough(ctx, llmclient.Request{
		Method:          req.Method,
		Endpoint:        endpoint,
		Operation:       req.Operation,
		Model:           req.Model,
		Stream:          req.Stream,
		StreamUncertain: req.StreamUncertain,
		RawBodyReader:   req.Body,
		Headers:         req.Headers,
	})
	if err != nil {
		return nil, err
	}
	return &core.PassthroughResponse{
		StatusCode: resp.StatusCode,
		Headers:    CloneHTTPHeaders(resp.Header),
		Body:       resp.Body,
	}, nil
}

// PassthroughEndpointPath returns the normalized path portion of a provider
// passthrough endpoint, preferring a semantic normalized endpoint when present.
func PassthroughEndpointPath(info *core.PassthroughRouteInfo) string {
	if info == nil {
		return ""
	}
	endpoint := strings.TrimSpace(info.NormalizedEndpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(info.RawEndpoint)
	}
	endpoint, _, _ = strings.Cut(endpoint, "?")
	if endpoint == "" {
		return ""
	}
	if !strings.HasPrefix(endpoint, "/") {
		endpoint = "/" + endpoint
	}
	return endpoint
}

// PassthroughEndpointSemantics names the semantic operation and request log path
// for one provider passthrough endpoint.
type PassthroughEndpointSemantics struct {
	Operation      string
	GenAIOperation string
	RequestLogPath string
}

// SemanticEnricher implements core.PassthroughSemanticEnricher from a static
// endpoint table. Endpoints missing from the table keep their request log path, or
// fall back to the generic /p/{provider}/... form when none is set.
type SemanticEnricher struct {
	providerType string
	endpoints    map[string]PassthroughEndpointSemantics
}

// NewSemanticEnricher builds a SemanticEnricher for a provider type from its
// endpoint table; keys are normalized endpoint paths such as "/embeddings".
func NewSemanticEnricher(providerType string, endpoints map[string]PassthroughEndpointSemantics) SemanticEnricher {
	return SemanticEnricher{providerType: providerType, endpoints: endpoints}
}

// NewOpenAICompatibleSemanticEnricher describes the common inference surface
// while retaining the concrete provider type used to select the enricher.
func NewOpenAICompatibleSemanticEnricher(providerType string) SemanticEnricher {
	return NewSemanticEnricher(providerType, map[string]PassthroughEndpointSemantics{
		"/chat/completions": {Operation: providerType + ".chat_completions", GenAIOperation: "chat", RequestLogPath: "/v1/chat/completions"},
		"/responses":        {Operation: providerType + ".responses", GenAIOperation: "chat", RequestLogPath: "/v1/responses"},
		"/embeddings":       {Operation: providerType + ".embeddings", GenAIOperation: "embeddings", RequestLogPath: "/v1/embeddings"},
	})
}

// ProviderType returns the provider type this enricher serves.
func (e SemanticEnricher) ProviderType() string {
	return e.providerType
}

// Enrich annotates passthrough route info with the provider's semantic
// operation and request log path for known endpoints.
func (e SemanticEnricher) Enrich(_ *core.RequestSnapshot, _ *core.WhiteBoxPrompt, info *core.PassthroughRouteInfo) *core.PassthroughRouteInfo {
	if info == nil {
		return nil
	}
	enriched := *info
	normalizedEndpoint := strings.TrimLeft(strings.TrimSpace(PassthroughEndpointPath(&enriched)), "/")
	if semantics, ok := e.endpoints["/"+normalizedEndpoint]; ok {
		enriched.SemanticOperation = semantics.Operation
		enriched.GenAIOperation = semantics.GenAIOperation
		enriched.RequestLogPath = semantics.RequestLogPath
	} else if strings.TrimSpace(enriched.RequestLogPath) == "" && normalizedEndpoint != "" {
		enriched.RequestLogPath = "/p/" + e.providerType + "/" + normalizedEndpoint
	}
	return &enriched
}
