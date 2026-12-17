package llmclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"
	"golang.org/x/net/http/httpguts"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

// maxErrorBodyBytes caps how much of an upstream error body is read into
// memory. It matches core's request log capture cap; a misbehaving upstream that
// answers an error status with an endless body must not be buffered whole.
const maxErrorBodyBytes = 64 * 1024

// extractModel attempts to extract the model name from a request body
// UnknownModel is the model label reported for requests whose model cannot be
// recovered from the request body (body-less discovery GETs, availability
// probes, multipart uploads). Hook consumers that attribute traffic per model
// should treat it as "not model-attributed".
const UnknownModel = "unknown"

func extractModel(body any) string {
	if body == nil {
		return UnknownModel
	}

	// Try ChatRequest
	if chatReq, ok := body.(*core.ChatRequest); ok && chatReq != nil {
		return chatReq.Model
	}

	// Try ResponsesRequest
	if respReq, ok := body.(*core.ResponsesRequest); ok && respReq != nil {
		return respReq.Model
	}

	// Try AudioSpeechRequest. Transcription has no JSON body (multipart upload),
	// so its model cannot be recovered here and stays "unknown".
	if speechReq, ok := body.(*core.AudioSpeechRequest); ok && speechReq != nil {
		return speechReq.Model
	}

	// Unknown request type
	return UnknownModel
}

// marshalBody encodes a request body. A chat or Responses request encodes
// itself, so its MarshalJSON is called directly: json.Marshal would copy the
// whole result a second time to compact and HTML-escape it. That pass only
// ever changed the request's top-level unknown members, which now go out as
// the client wrote them. The result is still checked to be valid JSON; one
// that is not is left to json.Marshal to report.
func marshalBody(body any) ([]byte, error) {
	var self json.Marshaler
	switch b := body.(type) {
	case *core.ChatRequest:
		if b != nil {
			self = b
		}
	case *core.ResponsesRequest:
		if b != nil {
			self = b
		}
	}
	if self != nil {
		if out, err := self.MarshalJSON(); err == nil && gjson.ValidBytes(out) {
			return out, nil
		}
	}
	return json.Marshal(body)
}

// extractStatusCode tries to extract HTTP status code from an error
func extractStatusCode(err error) int {
	if gwErr, ok := errors.AsType[*core.GatewayError](err); ok {
		return gwErr.StatusCode
	}

	// Network or unknown error
	return 0
}

// doHTTPRequest executes a single HTTP request without retries and returns the
// live upstream response. Metrics hooks are called at the logical request
// level, not here, to avoid counting each attempt separately.
// When onDispatch is non-nil, it is invoked only after local request building
// succeeds and right before the upstream HTTP round-trip begins, so local
// request-build errors never emit upstream attempt telemetry.
func (c *Client) doHTTPRequest(ctx context.Context, req Request, onDispatch func()) (*http.Response, error) {
	httpReq, err := c.buildRequest(withUpstreamTimeouts(ctx), req)
	if err != nil {
		// The transport owns closing the body once the request reaches it;
		// a request that never gets there must release the reader here.
		closeRawBodyReader(req)
		return nil, err
	}

	if onDispatch != nil {
		onDispatch()
	}
	resp, err := httpclient.Do(c.httpClient, httpReq)
	if err != nil {
		logTransportError("provider request failed", c.config.ProviderName, req.Endpoint, err)
		return nil, core.NewProviderError(c.config.ProviderName, providerErrorStatusCode(err), transportErrorMessage(err), err)
	}
	return resp, nil
}

// withUpstreamTimeouts applies the per-attempt timeouts resolved for the
// request's model (see core.RequestModelResolution.Timeouts) unless the
// context already carries explicit overrides.
func withUpstreamTimeouts(ctx context.Context) context.Context {
	if !httpclient.AttemptTimeoutsFromContext(ctx).IsZero() {
		return ctx
	}
	return httpclient.WithAttemptTimeouts(ctx, upstreamTimeouts(ctx))
}

// upstreamTimeouts returns the per-attempt timeouts in effect for ctx:
// explicit overrides first, then the ones resolved for the request's model.
func upstreamTimeouts(ctx context.Context) httpclient.AttemptTimeouts {
	if timeouts := httpclient.AttemptTimeoutsFromContext(ctx); !timeouts.IsZero() {
		return timeouts
	}
	workflow := core.GetWorkflow(ctx)
	if workflow == nil || workflow.Resolution == nil {
		return httpclient.AttemptTimeouts{}
	}
	timeouts := workflow.Resolution.Timeouts
	return httpclient.AttemptTimeouts{
		Timeout:               timeouts.Timeout,
		ResponseHeaderTimeout: timeouts.ResponseHeaderTimeout,
	}
}

// logTransportError records the transport error for operators, including the
// upstream URL the client never sees — minus any credential an operator
// embedded in a custom base_url.
func logTransportError(message, providerName, endpoint string, err error) {
	slog.Warn(message,
		"provider", providerName,
		"endpoint", endpoint,
		"error", sanitizedTransportError(err),
	)
}

// sanitizedTransportError renders a transport error with the upstream URL
// stripped of userinfo, query and fragment: a base_url may carry a token in
// any of them, and secrets must not reach the logs either.
func sanitizedTransportError(err error) string {
	if err == nil {
		return ""
	}
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err.Error()
	}
	inner := "unknown error"
	if urlErr.Err != nil {
		inner = urlErr.Err.Error()
	}
	return fmt.Sprintf("%s %q: %s", urlErr.Op, redactedURL(urlErr.URL), inner)
}

func redactedURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "[unparsable url]"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}

// transportErrorMessage summarizes a transport failure for the client. The
// raw error embeds the upstream URL (a private hostname, an Azure deployment
// path, or a token an operator put in a custom base_url), so it is logged
// server-side and never returned. The summary still distinguishes the failure
// modes operators triage by, and providerErrorStatusCode keeps the status
// mapping (timeout 504, everything else 502).
func transportErrorMessage(err error) string {
	switch {
	case isTimeoutError(err):
		return "provider request timed out"
	case errors.Is(err, context.Canceled):
		return "provider request canceled"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "provider refused the connection"
	case isTLSError(err):
		return "TLS handshake with provider failed"
	case isDNSError(err):
		return "provider host could not be resolved"
	default:
		return "failed to send request to provider"
	}
}

// readErrorMessage summarizes a failure while reading the upstream response
// body. Like transportErrorMessage it withholds the connection details the
// raw error carries (local and upstream addresses).
func readErrorMessage(err error) string {
	if isTimeoutError(err) {
		return "timed out reading provider response"
	}
	return "failed to read provider response"
}

func isTLSError(err error) bool {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	// Handshake failures the standard library reports as plain messages
	// ("tls: first record does not look like a TLS handshake", "x509: ...").
	message := err.Error()
	return strings.Contains(message, "tls:") || strings.Contains(message, "x509:")
}

func isDNSError(err error) bool {
	_, ok := errors.AsType[*net.DNSError](err)
	return ok
}

// closeRawBodyReader releases a caller-supplied streaming body when the
// request fails before reaching the HTTP transport, which otherwise closes it
// on every path. Pipe-backed uploads (files, audio transcription) rely on
// this to unblock their producer goroutines instead of leaking them — and the
// upload buffers they pin — for the process lifetime.
func closeRawBodyReader(req Request) {
	if closer, ok := req.RawBodyReader.(io.Closer); ok {
		_ = closer.Close()
	}
}

// doRequest executes a single HTTP request without retries.
// Note: Metrics hooks are called at the DoRaw level, not here, to avoid
// counting each retry attempt as a separate request.
func (c *Client) doRequest(ctx context.Context, req Request, onDispatch func()) (*Response, error) {
	resp, err := c.doHTTPRequest(ctx, req, onDispatch)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// Successful responses are read whole (large results are legitimate);
	// error bodies are bounded — they only feed error parsing and request log
	// capture, both of which cap at the same size.
	reader := io.Reader(resp.Body)
	if resp.StatusCode >= http.StatusBadRequest {
		reader = io.LimitReader(resp.Body, maxErrorBodyBytes)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		logTransportError("reading provider response failed", c.config.ProviderName, req.Endpoint, err)
		return nil, attachResponseHeaders(core.NewProviderError(c.config.ProviderName, providerErrorStatusCode(err), readErrorMessage(err), err), resp.Header)
	}

	return &Response{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Header:      resp.Header,
		Body:        body,
	}, nil
}

// buildRequest creates an HTTP request from a Request
func (c *Client) buildRequest(ctx context.Context, req Request) (*http.Request, error) {
	// Validate request
	if req.Method == "" {
		return nil, core.NewInvalidRequestError("HTTP method is required", nil)
	}
	if req.Endpoint == "" {
		return nil, core.NewInvalidRequestError("endpoint is required", nil)
	}

	// Validate HTTP method
	switch req.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
		// Valid methods
	default:
		return nil, core.NewInvalidRequestError(fmt.Sprintf("invalid HTTP method: %s", req.Method), nil)
	}

	url := c.BaseURL() + req.Endpoint

	var bodyReader io.Reader
	bodySources := 0
	if req.Body != nil {
		bodySources++
	}
	if req.RawBody != nil {
		bodySources++
	}
	if req.RawBodyReader != nil {
		bodySources++
	}
	if bodySources > 1 {
		return nil, core.NewInvalidRequestError("Body, RawBody, and RawBodyReader are mutually exclusive", nil)
	}
	if req.RawBodyReader != nil {
		bodyReader = req.RawBodyReader
	} else if req.RawBody != nil {
		bodyReader = bytes.NewReader(req.RawBody)
	} else if req.Body != nil {
		bodyBytes, err := marshalBody(req.Body)
		if err != nil {
			return nil, core.NewInvalidRequestError("failed to marshal request", err)
		}
		bodyReader = bytes.NewReader(bodyBytes)
	}

	httpReq, err := http.NewRequestWithContext(ctx, req.Method, url, bodyReader)
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to create request", err)
	}
	if req.RawBodyReader != nil && req.RawBodyLength > 0 {
		httpReq.ContentLength = req.RawBodyLength
	}

	// Set default content type for requests with body
	if req.Body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	// Apply provider-specific headers
	if c.headerSetter != nil {
		c.headerSetter(httpReq)
	}

	// Apply request-specific headers, including the ones prompt-phase plugins
	// asked to add. A plugin may not set a credential header, one that frames the
	// connection or describes the body, or one the provider or the gateway owns
	// (core.IsPluginUpstreamHeaderDenied). For every other name its value
	// replaces both the one the request carried and the one the provider's
	// header hook set above: the provider wins only on the denied names.
	for key, values := range requestHeadersWithPluginOverrides(ctx, req.Headers) {
		httpReq.Header.Del(key)
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	// Forward the client's Idempotency-Key so the provider can deduplicate
	// retries of this request, including this client's own. Gateway-internal
	// calls (guardrails, plugins) share the request context but send their own
	// body, so they never carry it; an explicit header is left alone.
	if key := core.IdempotencyKey(ctx); key != "" &&
		core.GetRequestOrigin(ctx) == core.RequestOriginExternal &&
		httpReq.Header.Get(core.IdempotencyKeyHeader) == "" {
		httpReq.Header.Set(core.IdempotencyKeyHeader, key)
	}

	return httpReq, nil
}

// requestHeadersWithPluginOverrides merges the headers plugins wrote to
// Exchange.Headers.Upstream into the request headers. It returns reqHeaders
// unchanged when no plugin set any header.
//
// Only external traffic carries them. Gateway-internal inference issued by a
// plugin — its Host on behalf of an LLM-based guardrail, for example — is built
// on a context derived from the request that triggered it, so it would
// otherwise inherit headers chosen for the client's provider and send them to
// the model the gateway picked for itself. Origin is the same signal the
// idempotency-key forwarding above uses to tell the two apart.
func requestHeadersWithPluginOverrides(ctx context.Context, reqHeaders http.Header) http.Header {
	if core.GetRequestOrigin(ctx) != core.RequestOriginExternal {
		return reqHeaders
	}
	extra := core.PluginUpstreamHeaders(ctx)
	if len(extra) == 0 {
		return reqHeaders
	}
	merged := reqHeaders.Clone()
	if merged == nil {
		merged = http.Header{}
	}
	for key, values := range extra {
		canonical := http.CanonicalHeaderKey(key)
		if core.IsPluginUpstreamHeaderDenied(canonical) {
			continue
		}
		// A name or value the transport would refuse fails the whole call, so
		// a plugin bug would read as a provider outage on every attempt. Drop
		// the header instead, and never log the value.
		if !httpguts.ValidHeaderFieldName(canonical) {
			slog.Warn("dropped plugin upstream header with an invalid name", "request_id", core.GetRequestID(ctx))
			continue
		}
		if !validHeaderValues(values) {
			slog.Warn("dropped plugin upstream header with an invalid value", "request_id", core.GetRequestID(ctx), "header", canonical)
			continue
		}
		// The request headers may spell the name differently. Leaving that
		// copy would let map order decide which value reaches the wire.
		for existing := range merged {
			if existing != canonical && strings.EqualFold(existing, canonical) {
				delete(merged, existing)
			}
		}
		merged[canonical] = append([]string(nil), values...)
	}
	return merged
}

func validHeaderValues(values []string) bool {
	for _, value := range values {
		if !httpguts.ValidHeaderFieldValue(value) {
			return false
		}
	}
	return true
}

func providerErrorStatusCode(err error) int {
	if isTimeoutError(err) {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	message := strings.ToLower(err.Error())
	return strings.Contains(message, "client.timeout exceeded") ||
		strings.Contains(message, "timeout awaiting response headers")
}

// isLocalRequestBuildError reports whether err originated from buildRequest
// (e.g. an empty endpoint, an invalid HTTP method, mutually-exclusive bodies,
// or a marshal failure). Such errors are caller-side: they will repeat
// deterministically on retry and must not be charged to the circuit breaker
// because the upstream provider was never contacted.
//
// buildRequest is the only producer of *core.GatewayError with type
// ErrorTypeInvalidRequest along the doRequest/doHTTPRequest path — the other
// transport-layer wrappers all use NewProviderError. ParseProviderError runs
// only on a returned response body, so an InvalidRequest seen in the
// transport-error branch can only have come from buildRequest.
func isLocalRequestBuildError(err error) bool {
	if err == nil {
		return false
	}
	var gatewayErr *core.GatewayError
	if !errors.As(err, &gatewayErr) || gatewayErr == nil {
		return false
	}
	return gatewayErr.Type == core.ErrorTypeInvalidRequest
}

func isClientTimeoutGatewayError(err error) bool {
	var gatewayErr *core.GatewayError
	if !errors.As(err, &gatewayErr) || gatewayErr == nil {
		return isTimeoutError(err)
	}
	if gatewayErr.StatusCode != http.StatusGatewayTimeout {
		return false
	}
	if isTimeoutError(gatewayErr.Err) {
		return true
	}
	return isTimeoutError(gatewayErr)
}
