package core

import (
	"bytes"
	"context"
	"io"
	"net/http"
)

// PassthroughRequest is the transport-oriented request for opaque provider-native forwarding.
type PassthroughRequest struct {
	Method    string
	Endpoint  string
	Operation string // optional semantic GenAI operation derived at ingress
	Model     string // optional model derived from the opaque request body
	Stream    bool   // explicit streaming intent derived from the request body
	// StreamUncertain means ingress intentionally stopped its bounded body peek
	// before it could prove whether this opaque request streams.
	StreamUncertain bool
	Body            io.ReadCloser
	ContentLength   int64 // Positive only when the parsed request body length is known.
	Headers         http.Header
	ProviderName    string // optional: concrete configured provider instance name for name-based routing
}

// PassthroughResponse is the raw upstream response for opaque forwarding.
// Body is an io.ReadCloser returned by the upstream provider, and callers are
// responsible for closing it when they are finished with the response body.
type PassthroughResponse struct {
	StatusCode int
	Headers    map[string][]string
	Body       io.ReadCloser
}

// WithJSONBody returns the response carrying body, a JSON document the gateway
// wrote from the upstream's, in place of the upstream body: the same status
// and headers, without the ones that described the replaced bytes (length,
// encoding, digests, validators). The upstream body is the caller's to close.
func (r *PassthroughResponse) WithJSONBody(body []byte) *PassthroughResponse {
	headers := make(http.Header, len(r.Headers)+1)
	for key, values := range r.Headers {
		headers[key] = append([]string(nil), values...)
	}
	for _, name := range []string{"Content-Length", "Content-Encoding", "Content-MD5", "Digest", "ETag"} {
		headers.Del(name)
	}
	headers.Set("Content-Type", "application/json")
	return &PassthroughResponse{
		StatusCode: r.StatusCode,
		Headers:    headers,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

// PassthroughProvider supports opaque provider-native forwarding.
type PassthroughProvider interface {
	Passthrough(ctx context.Context, req *PassthroughRequest) (*PassthroughResponse, error)
}

// RoutablePassthrough resolves a provider type before issuing an opaque
// passthrough request.
type RoutablePassthrough interface {
	Passthrough(ctx context.Context, providerType string, req *PassthroughRequest) (*PassthroughResponse, error)
}

// PassthroughSemanticEnricher derives provider-specific passthrough metadata
// from ingress transport and best-effort prompt state before execution
// workflow resolution runs.
type PassthroughSemanticEnricher interface {
	ProviderType() string
	Enrich(snapshot *RequestSnapshot, prompt *WhiteBoxPrompt, info *PassthroughRouteInfo) *PassthroughRouteInfo
}

// PassthroughCostFilter returns nil for unmatched routes. Its predicate lets
// a matching JSON response report a charge without token counts.
type PassthroughCostFilter func(method, endpoint string) func(map[string]any) bool
