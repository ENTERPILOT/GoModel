package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/edenai"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/usage"
)

func TestBuildPassthroughHeadersSkipsConfiguredUserPathHeader(t *testing.T) {
	ctx := core.WithUserPathHeaderName(context.Background(), "X-Tenant-Path")
	headers := http.Header{}
	headers.Set("X-Tenant-Path", "/team/alpha")
	headers.Set(core.UserPathHeader, "/team/default")
	headers.Set("OpenAI-Beta", "responses=v1")

	got := buildPassthroughHeaders(ctx, headers)
	value := got.Get("X-Tenant-Path")
	require.Empty(t, value)
	value = got.Get(core.UserPathHeader)
	require.Empty(t, value, "%s should not be forwarded, got %q", core.UserPathHeader, value)
	value = got.Get("OpenAI-Beta")
	require.Equal(t, "responses=v1", value)
}

func TestPassthroughCostFilterRegistration(t *testing.T) {
	factory := providers.NewProviderFactory()
	reg := edenai.Registration
	factory.Add(reg)
	registered := factory.PassthroughCostOnlyFilters()
	reg.PassthroughCostOnlyFilter = nil
	factory.Add(reg)

	for _, tt := range []struct {
		name       string
		filters    map[string]core.PassthroughCostFilter
		body       string
		wantTokens int
		wantCost   string
	}{
		{"registered", registered, `{"status":"success","cost":0.015}`, 0, "0.015"},
		{"reported zero", registered, `{"status":"success","cost":0}`, 0, "0"},
		{"with tokens", registered, `{"status":"success","cost":0.015,"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}`, 6, "0.015"},
		{"after removal", factory.PassthroughCostOnlyFilters(), `{"status":"success","cost":0.015}`, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider := costPassthroughProvider(jsonHeader(), strings.NewReader(tt.body))
			provider.providerNames = map[string]string{"ocr": "expert"}
			provider.providerTypes = map[string]string{"ocr": "edenai"}
			srv, logger := costGateway(t, provider, returnCosts, func(cfg *Config) {
				cfg.PassthroughSemanticEnrichers = factory.PassthroughSemanticEnrichers()
				cfg.PassthroughCostOnlyFilters = tt.filters
			})
			rec := postJSON(t, srv, "/p/expert/universal-ai", `{"model":"ocr"}`)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tt.wantCost, rec.Header().Get(responseCostHeader))
			if tt.wantCost == "" {
				assert.Empty(t, logger.entries)
				return
			}
			require.Len(t, logger.entries, 1)
			assert.Equal(t, "expert", logger.entries[0].ProviderName)
			assert.Equal(t, usage.CostSourceEdenAICost, logger.entries[0].CostSource)
			assert.Equal(t, tt.wantTokens, logger.entries[0].TotalTokens)
		})
	}
}

// TestDefaultEnabledPassthroughProvidersIncludesMatrixProviders asserts that
// the default allowlist contains the providers the matrix marks passthrough ✅,
// so the default handler does not reject those requests before contacting the
// upstream. hetzner was caught by greptile P1 on PR #701; jev is reachable
// only through passthrough, so leaving it out would make the provider inert.
func TestDefaultEnabledPassthroughProvidersIncludesMatrixProviders(t *testing.T) {
	for _, providerType := range []string{"hetzner", "jev"} {
		found := slices.Contains(defaultEnabledPassthroughProviders, providerType)
		require.True(t, found, "defaultEnabledPassthroughProviders = %v, want %s included", defaultEnabledPassthroughProviders, providerType)
	}
}

// TestDefaultEnabledPassthroughProvidersIncludesEdenAI asserts that the default
// allowlist contains edenai — the provider matrix marks edenai passthrough ✅,
// and the default handler must not reject those requests before contacting the
// upstream.
func TestDefaultEnabledPassthroughProvidersIncludesEdenAI(t *testing.T) {
	require.Contains(t, defaultEnabledPassthroughProviders, "edenai", "defaultEnabledPassthroughProviders = %v, want edenai included", defaultEnabledPassthroughProviders)
}

// A successful non-streaming JSON passthrough response must produce a usage
// entry from its usage member — the same accounting SSE streams get from the
// stream usage observer. Covers the /p/{provider} surface directly.
func TestProxyPassthroughNonStreamingLogsUsage(t *testing.T) {
	body := `{"id":"msg_p","type":"message","model":"claude-fable-5","usage":{"input_tokens":42,"output_tokens":6}}`
	resp := &core.PassthroughResponse{
		StatusCode: http.StatusOK,
		Headers:    map[string][]string{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}

	c, rec := echotest.Post(t, "/p/anthropic/messages", `{}`)

	info := &core.PassthroughRouteInfo{Provider: "anthropic", RawEndpoint: "messages", Model: "claude-fable-5"}
	err := proxyPassthroughResponse(c, nil, usageLogger, nil, "anthropic", "anthropic", "messages", info, resp)
	require.NoError(t, err)
	require.Equal(t, body, rec.Body.String())
	require.Len(t, usageLogger.entries, 1)

	entry := usageLogger.entries[0]
	assert.Equal(t, 42, entry.InputTokens)
	assert.Equal(t, 6, entry.OutputTokens)
	assert.Equal(t, "msg_p", entry.ProviderID)
}

func TestProxyPassthroughEdenAIUniversalCost(t *testing.T) {
	const success = `{"status":"success","cost":"0.015","output":{"text":"example"}}`
	factory := providers.NewProviderFactory()
	factory.Add(edenai.Registration)
	costFilters := factory.PassthroughCostOnlyFilters()
	for _, tt := range []struct {
		name, provider, method, endpoint, body string
		wantCost                               bool
	}{
		{"without usage", "edenai", "POST", "universal-ai", success, true},
		{"null usage", "edenai", "POST", "/universal-ai/", `{"status":"success","usage":null,"cost":0.015}`, true},
		{"null tokens", "edenai", "POST", "universal-ai", `{"status":"success","usage":{"input_tokens":null,"output_tokens":null},"cost":0.015}`, true},
		{"malformed usage", "edenai", "POST", "universal-ai", `{"status":"success","usage":[],"cost":0.015}`, false},
		{"missing status", "edenai", "POST", "universal-ai", `{"cost":0.015}`, false},
		{"null cost", "edenai", "POST", "universal-ai", `{"status":"success","cost":null}`, false},
		{"infinite cost", "edenai", "POST", "universal-ai", `{"status":"success","cost":"Inf"}`, false},
		{"empty usage", "edenai", "POST", "universal-ai?test=1", `{"status":"success","usage":{},"cost":0.015}`, true},
		{"zero tokens", "edenai", "POST", "universal-ai", `{"status":"success","usage":{"total_tokens":0},"cost":0.015}`, true},
		{"missing cost", "edenai", "POST", "universal-ai", `{"status":"success"}`, false},
		{"negative", "edenai", "POST", "universal-ai", `{"status":"success","cost":-1}`, false},
		{"invalid", "edenai", "POST", "universal-ai", `{"status":"success","cost":"NaN"}`, false},
		{"failed", "edenai", "POST", "universal-ai", `{"status":"fail","cost":0.015}`, false},
		{"async submission", "edenai", "POST", "universal-ai/async", success, false},
		{"poll", "edenai", "GET", "universal-ai/async/job", success, false},
		{"wrong method", "edenai", "GET", "universal-ai", success, false},
		{"another provider", "openai", "POST", "universal-ai", success, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := echotest.Request(t, tt.method, "/p/expert/"+tt.endpoint, nil)
			ctx := core.WithAuthKeyID(c.Request().Context(), "key-1")
			c.SetRequest(c.Request().WithContext(core.WithRequestLabels(ctx, []string{"ocr"})))
			logger := &collectingUsageLogger{config: usage.Config{Enabled: true}}
			info := &core.PassthroughRouteInfo{Model: "ocr/ocr/amazon"}
			resp := &core.PassthroughResponse{
				StatusCode: http.StatusOK,
				Headers:    map[string][]string{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
			}
			service := passthroughService{usageLogger: logger, passthroughCostOnlyFilters: costFilters}
			require.NoError(t, service.proxyPassthroughResponse(c, tt.provider, "expert", tt.endpoint, info, resp))
			assert.Equal(t, tt.body, rec.Body.String())
			if !tt.wantCost {
				assert.Empty(t, logger.entries)
				return
			}
			require.Len(t, logger.entries, 1)
			entry := logger.entries[0]
			assert.Equal(t, "expert", entry.ProviderName)
			assert.Equal(t, info.Model, entry.Model)
			assert.Equal(t, "key-1", entry.AuthKeyID)
			assert.Equal(t, []string{"ocr"}, entry.Labels)
			assert.Zero(t, entry.TotalTokens)
			assert.Equal(t, usage.CostSourceEdenAICost, entry.CostSource)
			require.NotNil(t, entry.TotalCost)
			assert.InDelta(t, 0.015, *entry.TotalCost, 1e-10)
			assert.NotContains(t, entry.RawData, "output")
		})
	}
}

// A stream the client abandons is recorded once, as a client disconnect. The
// error must not escape to the central error handler, which would log the
// same request again as a gateway 500.
func TestProxyPassthroughStreamClientDisconnectIsNotReturned(t *testing.T) {
	var logs bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(original)
	})

	chunk := "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	resp := &core.PassthroughResponse{
		StatusCode: http.StatusOK,
		Headers:    map[string][]string{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(io.MultiReader(strings.NewReader(chunk), iotest.ErrReader(context.Canceled))),
	}

	c, rec := echotest.Post(t, "/v1/messages", `{}`)
	ctx, cancel := context.WithCancel(c.Request().Context())
	cancel()
	c.SetRequest(c.Request().WithContext(ctx))

	info := &core.PassthroughRouteInfo{Provider: "anthropic", RawEndpoint: "messages", Model: "claude-fable-5"}
	require.NoError(t, proxyPassthroughResponse(c, nil, nil, nil, "anthropic", "anthropic", "messages", info, resp))
	assert.Equal(t, chunk, rec.Body.String())

	logOutput := logs.String()
	assert.Contains(t, logOutput, `"msg":"stream terminated abnormally"`)
	assert.Contains(t, logOutput, `"error_type":"client_disconnected"`)
	assert.NotContains(t, logOutput, `"level":"ERROR"`)
}

// brokenClientWriter fails every body write the way a closed client
// connection does.
type brokenClientWriter struct {
	http.ResponseWriter
}

func (brokenClientWriter) Write([]byte) (int, error) {
	return 0, &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}
}

// A response that breaks after its status line was sent is recorded on the
// request log entry before the handler returns, and is not returned as an error.
func TestRelayFailuresAreRecordedNotReturned(t *testing.T) {
	jsonHeaders := map[string][]string{"Content-Type": {"application/json"}}
	truncatedBody := func() io.ReadCloser {
		return io.NopCloser(io.MultiReader(strings.NewReader(`{"id":"msg_1",`), iotest.ErrReader(io.ErrUnexpectedEOF)))
	}
	info := &core.PassthroughRouteInfo{Provider: "anthropic", RawEndpoint: "messages", Model: "claude-fable-5"}

	tests := []struct {
		name          string
		brokenClient  bool
		relay         func(c *echo.Context) error
		wantStatus    int
		wantErrorType string
	}{
		{
			name: "passthrough body cut short by the provider",
			relay: func(c *echo.Context) error {
				resp := &core.PassthroughResponse{StatusCode: http.StatusOK, Headers: jsonHeaders, Body: truncatedBody()}
				return proxyPassthroughResponse(c, nil, nil, nil, "anthropic", "anthropic", "messages", info, resp)
			},
			wantStatus:    http.StatusOK,
			wantErrorType: "stream_error",
		},
		{
			name:         "passthrough body the client stopped reading",
			brokenClient: true,
			relay: func(c *echo.Context) error {
				resp := &core.PassthroughResponse{StatusCode: http.StatusOK, Headers: jsonHeaders, Body: io.NopCloser(strings.NewReader(`{"id":"msg_1"}`))}
				return proxyPassthroughResponse(c, nil, nil, nil, "anthropic", "anthropic", "messages", info, resp)
			},
			wantStatus:    http.StatusOK,
			wantErrorType: "client_disconnected",
		},
		{
			// The provider's own error is already on the request log entry and stays
			// the recorded cause.
			name:         "relayed provider error the client stopped reading",
			brokenClient: true,
			relay: func(c *echo.Context) error {
				body := `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens is required"}}`
				resp := &core.PassthroughResponse{StatusCode: http.StatusBadRequest, Headers: jsonHeaders, Body: io.NopCloser(strings.NewReader(body))}
				return proxyPassthroughResponse(c, nil, nil, nil, "anthropic", "anthropic", "messages", info, resp)
			},
			wantStatus:    http.StatusBadRequest,
			wantErrorType: string(core.ErrorTypeInvalidRequest),
		},
		{
			name: "realtime signaling body cut short by the provider",
			relay: func(c *echo.Context) error {
				return relayRealtimeHTTPResponse(c, &http.Response{StatusCode: http.StatusCreated, Body: truncatedBody()}, "application/sdp")
			},
			wantStatus:    http.StatusCreated,
			wantErrorType: "stream_error",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var opts []echotest.Option
			if tc.brokenClient {
				opts = append(opts, echotest.WithResponseWriter(func(w http.ResponseWriter) http.ResponseWriter {
					return brokenClientWriter{ResponseWriter: w}
				}))
			}
			c, rec := echotest.Post(t, "/v1/messages", `{}`, opts...)
			entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
			c.Set(string(requestlog.LogEntryKey), entry)

			require.NoError(t, tc.relay(c))

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantErrorType, entry.ErrorType)
		})
	}
}

// Any complete-body success status must be accounted, not only 200: /p/ is
// provider-generic and a 201/202 JSON response can carry usage too.
func TestProxyPassthroughNonStreamingLogsUsageForNon200Success(t *testing.T) {
	for _, status := range []int{http.StatusCreated, http.StatusAccepted} {
		body := `{"id":"msg_p","model":"claude-fable-5","usage":{"input_tokens":42,"output_tokens":6}}`
		resp := &core.PassthroughResponse{
			StatusCode: status,
			Headers:    map[string][]string{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
		usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}

		c, rec := echotest.Post(t, "/p/anthropic/messages", `{}`)

		info := &core.PassthroughRouteInfo{Provider: "anthropic", RawEndpoint: "messages"}
		err := proxyPassthroughResponse(c, nil, usageLogger, nil, "anthropic", "anthropic", "messages", info, resp)
		require.NoError(t, err, "status %d: proxyPassthroughResponse: %v", status, err)
		require.Len(t, usageLogger.entries, 1)
		require.Equal(t, status, rec.Code)
	}
}

// Non-JSON media types and incomplete-body statuses must relay untouched with
// no usage entry: there is nothing trustworthy to account for. The media type
// is parsed, so JSON-adjacent types and parameters must not slip through.
func TestProxyPassthroughNonStreamingSkipsNonAccountableResponses(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
	}{
		{name: "non-JSON content type", status: http.StatusOK, contentType: "application/x-jsonl"},
		{name: "JSON-adjacent media type", status: http.StatusOK, contentType: "application/json-seq"},
		{name: "JSON only in a parameter", status: http.StatusOK, contentType: `text/plain; profile="application/json"`},
		{name: "partial content", status: http.StatusPartialContent, contentType: "application/json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"usage":{"input_tokens":42,"output_tokens":6}}`
			resp := &core.PassthroughResponse{
				StatusCode: tc.status,
				Headers:    map[string][]string{"Content-Type": {tc.contentType}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}
			usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}

			c, rec := echotest.Post(t, "/p/anthropic/messages", `{}`)

			info := &core.PassthroughRouteInfo{Provider: "anthropic", RawEndpoint: "messages"}
			err := proxyPassthroughResponse(c, nil, usageLogger, nil, "anthropic", "anthropic", "messages", info, resp)
			require.NoError(t, err)
			require.Equal(t, body, rec.Body.String())
			require.Empty(t, usageLogger.entries)
			require.Equal(t, tc.status, rec.Code)
		})
	}
}

// The passthrough contract proxies provider-native error bodies: the Anthropic
// SDK parses {"type":"error",...} and loses its typed errors — and the
// request_id — when the gateway rewrites the body into the OpenAI envelope.
func TestProxyPassthroughRelaysProviderErrorBody(t *testing.T) {
	body := `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: Field required"},"request_id":"req_011CexSaBK"}`
	resp := &core.PassthroughResponse{
		StatusCode: http.StatusBadRequest,
		Headers: map[string][]string{
			"Content-Type": {"application/json"},
			"X-Upstream":   {"must-not-leak"},
			"Set-Cookie":   {"session=secret"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}

	c, rec := echotest.Post(t, "/p/anthropic/messages", `{}`)

	info := &core.PassthroughRouteInfo{Provider: "anthropic", RawEndpoint: "messages"}
	require.NoError(t, proxyPassthroughResponse(c, nil, nil, nil, "anthropic", "anthropic", "messages", info, resp))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, body, rec.Body.String(), "error body not relayed verbatim")
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	for _, header := range []string{"X-Upstream", "Set-Cookie"} {
		assert.Empty(t, rec.Header().Get(header), "%s should not be relayed", header)
	}
}

// A provider error body the gateway cannot hand over as-is (an intermediary's
// HTML page, an empty body, an oversized payload) still has to reach the
// client as a parseable gateway error.
func TestProxyPassthroughConvertsUnrelayableErrorBody(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "HTML error page", contentType: "text/html", body: "<html>502</html>"},
		{name: "empty body", contentType: "application/json", body: ""},
		{name: "invalid JSON", contentType: "application/json", body: "{"},
		{name: "oversized body", contentType: "application/json", body: `{"error":"` + strings.Repeat("x", maxRelayedPassthroughErrorBytes) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &core.PassthroughResponse{
				StatusCode: http.StatusBadGateway,
				Headers:    map[string][]string{"Content-Type": {tc.contentType}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}

			c, rec := echotest.Post(t, "/p/anthropic/messages", `{}`)

			info := &core.PassthroughRouteInfo{Provider: "anthropic", RawEndpoint: "messages"}
			require.NoError(t, proxyPassthroughResponse(c, nil, nil, nil, "anthropic", "anthropic", "messages", info, resp))
			require.Equal(t, http.StatusBadGateway, rec.Code)
			assert.Contains(t, rec.Body.String(), `"error"`, "body is not a gateway error envelope")
		})
	}
}

// The ChatGPT Codex backend answers a streaming request with server-sent
// events and no Content-Type header. The stream the request asked for is
// still read as one: its usage is recorded and the client is told what it
// receives. Without the request's "stream": true, an untyped body stays opaque.
func TestProviderPassthroughRoute_ReadsUntypedStreamTheRequestAskedFor(t *testing.T) {
	const stream = "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.6-sol\"}}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.6-sol\",\"usage\":{\"input_tokens\":15,\"output_tokens\":5,\"total_tokens\":20}}}\n\n"
	tests := []struct {
		name            string
		body            string
		headers         http.Header
		wantContentType string
		wantUsage       bool
	}{
		{name: "no content type", body: `{"model":"gpt-5.6-sol","stream":true}`, headers: http.Header{"X-Oai-Request-Id": {"req_1"}}, wantContentType: "text/event-stream", wantUsage: true},
		{name: "empty content type", body: `{"model":"gpt-5.6-sol","stream":true}`, headers: http.Header{"Content-Type": {""}}, wantContentType: "text/event-stream", wantUsage: true},
		{name: "typed stream is unchanged", body: `{"model":"gpt-5.6-sol","stream":true}`, headers: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}, wantContentType: "text/event-stream; charset=utf-8", wantUsage: true},
		{name: "another content type is kept", body: `{"model":"gpt-5.6-sol","stream":true}`, headers: http.Header{"Content-Type": {"application/octet-stream"}}, wantContentType: "application/octet-stream"},
		{name: "request did not ask for a stream", body: `{"model":"gpt-5.6-sol"}`, headers: http.Header{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{passthroughResponse: &core.PassthroughResponse{
				StatusCode: http.StatusOK,
				Headers:    tt.headers,
				Body:       io.NopCloser(strings.NewReader(stream)),
			}}
			usageLog := &collectingUsageLogger{config: usage.Config{Enabled: true}}
			srv := New(mock, &Config{UsageLogger: usageLog})
			req := httptest.NewRequest(http.MethodPost, "/p/openai/responses", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, stream, rec.Body.String(), "the body is relayed unchanged")
			if tt.wantContentType != "" {
				assert.Equal(t, tt.wantContentType, rec.Header().Get("Content-Type"))
			} else {
				assert.NotContains(t, rec.Header().Get("Content-Type"), "text/event-stream")
			}
			if !tt.wantUsage {
				assert.Empty(t, usageLog.entries)
				return
			}
			require.Len(t, usageLog.entries, 1)
			assert.Equal(t, "gpt-5.6-sol", usageLog.entries[0].Model)
			assert.Equal(t, 15, usageLog.entries[0].InputTokens)
			assert.Equal(t, 5, usageLog.entries[0].OutputTokens)
		})
	}
}
