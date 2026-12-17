package server

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

type explodingReadCloser struct{}

func (r *explodingReadCloser) Read([]byte) (int, error) {
	return 0, errors.New("body should not be read")
}

func (r *explodingReadCloser) Close() error {
	return nil
}

type countingReadCloser struct {
	reader *strings.Reader
	read   int64
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += int64(n)
	return n, err
}

func (r *countingReadCloser) Close() error {
	return nil
}

// The snapshot is taken before authentication, so it must not read the body:
// RequestBodyCapture adds it once the caller has authenticated.
func TestRequestSnapshotCapture_DoesNotReadTheBody(t *testing.T) {
	body := &countingReadCloser{reader: strings.NewReader(`{"model":"gpt-5-mini","stream":true}`)}
	c, _ := echotest.Post(t, "/v1/chat/completions", "")
	c.Request().Body = body
	c.Request().ContentLength = int64(body.reader.Len())

	var snapshot *core.RequestSnapshot
	var env *core.WhiteBoxPrompt
	err := RequestSnapshotCapture()(func(c *echo.Context) error {
		snapshot = core.GetRequestSnapshot(c.Request().Context())
		env = core.GetWhiteBoxPrompt(c.Request().Context())
		return nil
	})(c)

	require.NoError(t, err)
	assert.Zero(t, body.read)
	require.NotNil(t, snapshot)
	assert.Nil(t, snapshot.CapturedBody())
	require.NotNil(t, env)
	assert.Equal(t, "chat_completions", env.OperationType)
	assert.False(t, env.JSONBodyParsed)
}

func TestRequestSnapshotCapture_SetsSnapshotAndSemantics(t *testing.T) {
	reqBody := `{"model":"gpt-5-mini","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema"}}`
	c, _ := echotest.Post(t, "/v1/chat/completions?foo=bar", reqBody, echotest.WithHeader("X-Request-ID", "req-123"), echotest.WithHeader("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"))

	var capturedFrame *core.RequestSnapshot
	var capturedEnv *core.WhiteBoxPrompt
	var downstreamBody string

	handler := RequestSnapshotCapture()(RequestBodyCapture()(func(c *echo.Context) error {
		capturedFrame = core.GetRequestSnapshot(c.Request().Context())
		capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
		bodyBytes, err := io.ReadAll(c.Request().Body)
		require.NoError(t, err)
		downstreamBody = string(bodyBytes)
		return c.String(http.StatusOK, "ok")
	}))

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedFrame)
	assert.Equal(t, http.MethodPost, capturedFrame.Method)
	assert.Equal(t, "/v1/chat/completions", capturedFrame.Path)
	assert.Equal(t, "application/json", capturedFrame.ContentType)
	assert.Equal(t, "req-123", capturedFrame.RequestID)
	assert.Empty(t, capturedFrame.UserPath)
	assert.Equal(t, []string{"bar"}, capturedFrame.GetQueryParams()["foo"])
	assert.Equal(t, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00", capturedFrame.GetTraceMetadata()["Traceparent"])
	assert.JSONEq(t, reqBody, string(capturedFrame.CapturedBody()))
	assert.False(t, capturedFrame.BodyNotCaptured)
	assert.JSONEq(t, reqBody, downstreamBody)
	require.NotNil(t, capturedEnv)
	assert.Equal(t, "openai_compat", capturedEnv.RouteType)
	assert.Equal(t, "chat_completions", capturedEnv.OperationType)
	assert.Equal(t, "gpt-5-mini", capturedEnv.RouteHints.Model)
	assert.True(t, capturedEnv.JSONBodyParsed)
	assert.Nil(t, capturedEnv.CachedChatRequest())
	assert.Nil(t, capturedEnv.CachedResponsesRequest())
	assert.Nil(t, capturedEnv.CachedEmbeddingRequest())
	assert.Nil(t, capturedEnv.CachedBatchRequest())
}

func TestRequestSnapshotCapture_PeeksSelectorsWithoutReadingWholeBody(t *testing.T) {
	largeContent := strings.Repeat("x", 256*1024)
	reqBody := `{"model":"gpt-5-mini","messages":[{"role":"user","content":"` + largeContent + `"}]}`
	body := &countingReadCloser{reader: strings.NewReader(reqBody)}
	c, _ := echotest.Post(t, "/v1/chat/completions", body)
	c.Request().ContentLength = int64(len(reqBody))

	var capturedFrame *core.RequestSnapshot
	var capturedEnv *core.WhiteBoxPrompt
	var readBeforeHandler int64
	var downstreamBody string

	handler := RequestSnapshotCapture()(func(c *echo.Context) error {
		readBeforeHandler = body.read
		capturedFrame = core.GetRequestSnapshot(c.Request().Context())
		capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
		bodyBytes, err := io.ReadAll(c.Request().Body)
		require.NoError(t, err)
		downstreamBody = string(bodyBytes)
		return c.String(http.StatusOK, "ok")
	})

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedFrame)
	assert.Nil(t, capturedFrame.CapturedBody())
	assert.False(t, capturedFrame.BodyNotCaptured)
	require.NotNil(t, capturedEnv)
	assert.Empty(t, capturedEnv.RouteHints.Model)
	assert.False(t, capturedEnv.JSONBodyParsed)
	assert.Less(t, readBeforeHandler, int64(len(reqBody)))
	assert.JSONEq(t, reqBody, downstreamBody)
}

func TestSemanticJSONBodyRefreshesPromptFromFullBody(t *testing.T) {
	largeContent := strings.Repeat("x", int(requestlog.MaxBodyCapture)+1)
	reqBody := `{"messages":[{"role":"user","content":"` + largeContent + `"}],"model":"gpt-5-mini","provider":"openai"}`
	c, _ := echotest.Post(t, "/v1/chat/completions", reqBody)

	snapshot := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/chat/completions",
		nil,
		nil,
		nil,
		"application/json",
		nil,
		true,
		"",
		nil,
	)
	ctx := core.WithRequestSnapshot(c.Request().Context(), snapshot)
	ctx = core.WithWhiteBoxPrompt(ctx, core.DeriveWhiteBoxPrompt(snapshot))
	c.SetRequest(c.Request().WithContext(ctx))

	bodyBytes, env, err := semanticJSONBody(c)
	require.NoError(t, err)
	assert.Len(t, bodyBytes, len(reqBody))
	require.NotNil(t, env)
	assert.True(t, env.JSONBodyParsed)
	assert.Equal(t, "gpt-5-mini", env.RouteHints.Model)
	assert.Equal(t, "openai", env.RouteHints.Provider)

	updated := core.GetRequestSnapshot(c.Request().Context())
	require.NotNil(t, updated)
	assert.True(t, updated.BodyNotCaptured)
	assert.Nil(t, updated.CapturedBodyView())
}

func TestStoreRequestBodySnapshot_PreservesPassthroughEnrichment(t *testing.T) {
	padding := strings.Repeat("x", int(requestSnapshotInlineBodyLimit)+1)
	reqBody := `{"model":"stub-model","padding":"` + padding + `","stream":true}`
	c, _ := echotest.Post(t, "/p/vllm/chat/completions", reqBody)

	snapshot := core.NewRequestSnapshot(
		http.MethodPost,
		"/p/vllm/chat/completions",
		nil,
		nil,
		nil,
		"application/json",
		nil,
		false,
		"",
		nil,
	)
	prompt := core.DeriveWhiteBoxPrompt(snapshot)
	require.NotNil(t, prompt)
	core.CachePassthroughRouteInfo(prompt, &core.PassthroughRouteInfo{
		Provider:           "vllm",
		ProviderName:       "vllm-eu",
		RawEndpoint:        "chat/completions",
		NormalizedEndpoint: "chat/completions",
		SemanticOperation:  "vllm.chat_completions",
		GenAIOperation:     "chat",
		StreamUncertain:    true,
		RequestLogPath:     "/v1/chat/completions",
		Model:              "stub-model",
	})
	ctx := core.WithRequestSnapshot(c.Request().Context(), snapshot)
	ctx = core.WithWhiteBoxPrompt(ctx, prompt)
	c.SetRequest(c.Request().WithContext(ctx))

	storeRequestBodySnapshot(c, []byte(reqBody))

	refreshed := core.GetWhiteBoxPrompt(c.Request().Context())
	require.NotNil(t, refreshed)
	info := refreshed.CachedPassthroughRouteInfo()
	require.NotNil(t, info)
	assert.Equal(t, "vllm", info.Provider)
	assert.Equal(t, "vllm-eu", info.ProviderName)
	assert.Equal(t, "chat/completions", info.NormalizedEndpoint)
	assert.Equal(t, "vllm.chat_completions", info.SemanticOperation)
	assert.Equal(t, "chat", info.GenAIOperation)
	assert.Equal(t, "/v1/chat/completions", info.RequestLogPath)
	assert.Equal(t, "stub-model", info.Model)
	assert.True(t, info.Stream)
	assert.False(t, info.StreamUncertain)
}

func TestRequestSnapshotCapture_NormalizesUserPathHeader(t *testing.T) {
	c, _ := echotest.Post(t, "/v1/chat/completions", `{"model":"gpt-5-mini","messages":[{"role":"user","content":"hi"}]}`, echotest.WithHeader(core.UserPathHeader, " team//alpha/user/ "))

	var capturedFrame *core.RequestSnapshot
	handler := RequestSnapshotCapture()(func(c *echo.Context) error {
		capturedFrame = core.GetRequestSnapshot(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedFrame)
	assert.Equal(t, "/team/alpha/user", capturedFrame.UserPath)
	assert.Equal(t, "/team/alpha/user", c.Request().Header.Get(core.UserPathHeader))
}

func TestRequestSnapshotCapture_StampsUserPathForNonIngressManagedModelEndpoints(t *testing.T) {
	// MCP, realtime, and audio endpoints take no snapshot, but their header
	// identity must still reach the context: session binding, rate limits,
	// budgets, and usage attribution read core.UserPathFromContext.
	for _, path := range []string{"/mcp", "/mcp/alpha", "/v1/realtime/calls", "/v1/audio/speech"} {
		t.Run(path, func(t *testing.T) {
			c, _ := echotest.Post(t, path, `{}`, echotest.WithHeader(core.UserPathHeader, " team//alpha/ "))

			var capturedUserPath string
			handler := RequestSnapshotCapture()(func(c *echo.Context) error {
				capturedUserPath = core.UserPathFromContext(c.Request().Context())
				assert.Nil(t, core.GetRequestSnapshot(c.Request().Context()))
				return c.String(http.StatusOK, "ok")
			})

			require.NoError(t, handler(c))
			assert.Equal(t, "/team/alpha", capturedUserPath)
			assert.Equal(t, "/team/alpha", c.Request().Header.Get(core.UserPathHeader))
		})
	}
}

func TestRequestSnapshotCapture_RejectsInvalidUserPathOnNonIngressManagedModelEndpoints(t *testing.T) {
	c, rec := echotest.Post(t, "/mcp", `{}`, echotest.WithHeader(core.UserPathHeader, "/team/../escape"))

	handler := RequestSnapshotCapture()(func(c *echo.Context) error {
		t.Fatal("handler must not run for an invalid user-path header")
		return nil
	})

	require.NoError(t, handler(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestRequestSnapshotCapture_SkipsUserPathStampingForNonModelEndpoints(t *testing.T) {
	c, _ := echotest.Get(t, "/admin/providers", echotest.WithHeader(core.UserPathHeader, "/team/alpha"))

	var capturedUserPath string
	handler := RequestSnapshotCapture()(func(c *echo.Context) error {
		capturedUserPath = core.UserPathFromContext(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	require.NoError(t, handler(c))
	assert.Empty(t, capturedUserPath)
}

func TestRequestSnapshotCapture_UsesConfiguredUserPathHeader(t *testing.T) {
	const headerName = "X-Tenant-Path"

	c, _ := echotest.Post(t, "/v1/chat/completions", `{"model":"gpt-5-mini","messages":[{"role":"user","content":"hi"}]}`, echotest.WithHeader(headerName, " team//alpha/user/ "))

	var capturedFrame *core.RequestSnapshot
	handler := RequestSnapshotCapture(headerName)(func(c *echo.Context) error {
		capturedFrame = core.GetRequestSnapshot(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedFrame)
	assert.Equal(t, "/team/alpha/user", capturedFrame.UserPath)
	assert.Equal(t, "/team/alpha/user", c.Request().Header.Get(headerName))
	assert.Equal(t, headerName, core.UserPathHeaderNameFromContext(c.Request().Context()))
}

func TestRequestSnapshotCapture_PreservesPassthroughRouteParams(t *testing.T) {
	c, _ := echotest.Post(t, "/p/openai/responses", `{"model":"gpt-5-mini"}`)
	c.SetPathValues(echo.PathValues{
		{Name: "provider", Value: "openai"},
		{Name: "endpoint", Value: "responses"},
	})

	var capturedFrame *core.RequestSnapshot
	var capturedEnv *core.WhiteBoxPrompt

	handler := RequestSnapshotCapture()(func(c *echo.Context) error {
		capturedFrame = core.GetRequestSnapshot(c.Request().Context())
		capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedFrame)
	assert.Equal(t, "openai", capturedFrame.GetRouteParams()["provider"])
	assert.Equal(t, "responses", capturedFrame.GetRouteParams()["endpoint"])
	require.NotNil(t, capturedEnv)
	assert.Equal(t, "provider_passthrough", capturedEnv.RouteType)
	assert.Equal(t, "openai", capturedEnv.RouteHints.Provider)
	assert.Equal(t, "responses", capturedEnv.RouteHints.Endpoint)
	if info := capturedEnv.CachedPassthroughRouteInfo(); assert.NotNil(t, info) {
		assert.Equal(t, "openai", info.Provider)
		assert.Equal(t, "responses", info.RawEndpoint)
		assert.Equal(t, "/p/openai/responses", info.RequestLogPath)
	}
}

func TestRequestSnapshotCapture_GeneratesRequestIDWhenMissing(t *testing.T) {
	reqBody := `{"model":"gpt-5-mini","messages":[{"role":"user","content":"hi"}]}`
	// A caller-supplied ID that is not a plain token is replaced, not echoed.
	c, rec := echotest.Post(t, "/v1/chat/completions", reqBody, echotest.WithHeader(core.RequestIDHeader, "req 123\x1b[31m"))

	var capturedFrame *core.RequestSnapshot
	var downstreamBody string

	handler := RequestSnapshotCapture()(func(c *echo.Context) error {
		capturedFrame = core.GetRequestSnapshot(c.Request().Context())
		bodyBytes, err := io.ReadAll(c.Request().Body)
		require.NoError(t, err)
		downstreamBody = string(bodyBytes)
		return c.String(http.StatusOK, "ok")
	})

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedFrame)
	require.NotEmpty(t, capturedFrame.RequestID)
	_, parseErr := uuid.Parse(capturedFrame.RequestID)
	require.NoError(t, parseErr)
	got := rec.Result().Header.Get("X-Request-ID")
	require.Equal(t, capturedFrame.RequestID, got)
	got = core.GetRequestID(c.Request().Context())
	require.Equal(t, capturedFrame.RequestID, got)
	assert.JSONEq(t, reqBody, downstreamBody)
}

func TestExtractTraceMetadata_JoinsMultipleHeaderValues(t *testing.T) {
	metadata := extractTraceMetadata(http.Header{
		"Traceparent": {"00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"},
		"Tracestate":  {"vendor=a", "vendor=b"},
		"Baggage":     {"foo=1", "bar=2"},
	})

	assert.Equal(t, "vendor=a,vendor=b", metadata["Tracestate"])
	assert.Equal(t, "foo=1,bar=2", metadata["Baggage"])
}

func TestModelValidation_UsesSemanticEnvelopeWithoutReadingBody(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}

	c, rec := echotest.Post(t, "/v1/chat/completions", &explodingReadCloser{}, echotest.WithHeader("X-Request-ID", "req-123"))

	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/chat/completions",
		nil,
		nil,
		nil,
		"application/json",
		[]byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`),
		false,
		"req-123",
		nil,
	)
	c.SetRequest(withRequestSnapshotAndPrompt(c.Request(), frame))

	handler := WorkflowResolution(provider)(func(c *echo.Context) error {
		return c.String(http.StatusOK, "ok")
	})

	err := handler(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestRequestSnapshotCapture_SkipsOversizedBodies(t *testing.T) {
	largeContent := strings.Repeat("x", int(requestlog.MaxBodyCapture)+128)
	reqBody := `{"model":"gpt-5-mini","messages":[{"role":"user","content":"` + largeContent + `"}]}`
	c, _ := echotest.Post(t, "/v1/chat/completions", reqBody)

	var capturedFrame *core.RequestSnapshot
	var downstreamBody string

	handler := RequestSnapshotCapture()(RequestBodyCapture()(func(c *echo.Context) error {
		capturedFrame = core.GetRequestSnapshot(c.Request().Context())
		bodyBytes, err := io.ReadAll(c.Request().Body)
		require.NoError(t, err)
		downstreamBody = string(bodyBytes)
		return c.String(http.StatusOK, "ok")
	}))

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedFrame)
	assert.Nil(t, capturedFrame.CapturedBody())
	assert.True(t, capturedFrame.BodyNotCaptured)
	assert.Len(t, downstreamBody, len(reqBody))
	assert.True(t, strings.HasPrefix(downstreamBody, `{"model":"gpt-5-mini"`))
	assert.True(t, strings.HasSuffix(downstreamBody, `"}]}`))
}

func TestRequestSnapshotCapture_ManagesFilesWithoutReadingMultipartBody(t *testing.T) {
	c, _ := echotest.Post(t, "/v1/files", &explodingReadCloser{}, echotest.WithContentType("multipart/form-data; boundary=test"))

	var capturedFrame *core.RequestSnapshot
	var capturedEnv *core.WhiteBoxPrompt

	handler := RequestSnapshotCapture()(func(c *echo.Context) error {
		capturedFrame = core.GetRequestSnapshot(c.Request().Context())
		capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedFrame)
	assert.Equal(t, "/v1/files", capturedFrame.Path)
	assert.Equal(t, "multipart/form-data; boundary=test", capturedFrame.ContentType)
	assert.Nil(t, capturedFrame.CapturedBody())
	assert.False(t, capturedFrame.BodyNotCaptured)
	require.NotNil(t, capturedEnv)
	assert.Equal(t, "files", capturedEnv.OperationType)
	assert.False(t, capturedEnv.JSONBodyParsed)
}

func TestRequestBodyBytes_UsesSnapshotReadOnlyBodyView(t *testing.T) {
	c, _ := echotest.Post(t, "/v1/chat/completions", &explodingReadCloser{})
	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/chat/completions",
		nil,
		nil,
		nil,
		"application/json",
		[]byte(`{"model":"gpt-4o-mini"}`),
		false,
		"req-body-bytes-123",
		nil,
	)
	c.SetRequest(c.Request().WithContext(core.WithRequestSnapshot(c.Request().Context(), frame)))

	body, err := requestBodyBytes(c)
	require.NoError(t, err)
	require.NotNil(t, body)
	assert.JSONEq(t, `{"model":"gpt-4o-mini"}`, string(body))

	view := frame.CapturedBodyView()
	require.NotNil(t, view)
	require.NotEmpty(t, view)
	require.Same(t, &view[0], &body[0])
}

func TestRequestBodyBytes_AttachesReadBodyToSnapshot(t *testing.T) {
	reqBody := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
	c, _ := echotest.Post(t, "/v1/chat/completions", reqBody)

	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/chat/completions",
		nil,
		nil,
		c.Request().Header,
		"application/json",
		nil,
		false,
		"req-body-capture-123",
		nil,
	)
	c.SetRequest(c.Request().WithContext(core.WithRequestSnapshot(c.Request().Context(), frame)))

	body, err := requestBodyBytes(c)
	require.NoError(t, err)
	assert.JSONEq(t, reqBody, string(body))

	updated := core.GetRequestSnapshot(c.Request().Context())
	require.NotNil(t, updated)
	assert.JSONEq(t, reqBody, string(updated.CapturedBody()))
	assert.False(t, updated.BodyNotCaptured)

	second, err := requestBodyBytes(c)
	require.NoError(t, err)
	assert.JSONEq(t, reqBody, string(second))

	view := updated.CapturedBodyView()
	require.NotEmpty(t, view)
	require.Same(t, &view[0], &second[0])
}

// largeChatBody returns a JSON chat body past the request log capture limit,
// which the snapshot therefore keeps no copy of.
func largeChatBody() string {
	padding := strings.Repeat("x", int(requestlog.MaxBodyCapture))
	return `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"` + padding + `"}]}`
}

func largeBodyTestContext(t testing.TB, body io.Reader) *echo.Context {
	t.Helper()
	c, _ := echotest.Post(t, "/v1/chat/completions", body)
	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/chat/completions",
		nil,
		nil,
		c.Request().Header,
		"application/json",
		nil,
		false,
		"req-large-body-123",
		nil,
	)
	c.SetRequest(c.Request().WithContext(core.WithRequestSnapshot(c.Request().Context(), frame)))
	return c
}

// The snapshot keeps no copy of a body past the request log capture limit, so
// the second and later readers must get the buffer the first one read rather
// than reading and scanning the whole body again.
func TestRequestBodyBytes_ReadsBodyPastCaptureLimitOnce(t *testing.T) {
	reqBody := largeChatBody()
	stream := &countingReadCloser{reader: strings.NewReader(reqBody)}
	c := largeBodyTestContext(t, stream)

	first, err := requestBodyBytes(c)
	require.NoError(t, err)
	require.Equal(t, reqBody, string(first))

	snapshot := core.GetRequestSnapshot(c.Request().Context())
	require.NotNil(t, snapshot)
	require.True(t, snapshot.BodyNotCaptured)
	require.Nil(t, snapshot.CapturedBodyView())
	semantics := core.GetWhiteBoxPrompt(c.Request().Context())
	require.NotNil(t, semantics)
	assert.Equal(t, "gpt-4o-mini", semantics.RouteHints.Model)

	second, err := requestBodyBytes(c)
	require.NoError(t, err)
	require.Same(t, &first[0], &second[0])
	assert.Equal(t, int64(len(reqBody)), stream.read)
	assert.Same(t, snapshot, core.GetRequestSnapshot(c.Request().Context()))
	assert.Same(t, semantics, core.GetWhiteBoxPrompt(c.Request().Context()))

	// The handler still decodes the live request body.
	remaining, err := io.ReadAll(c.Request().Body)
	require.NoError(t, err)
	assert.Equal(t, reqBody, string(remaining))
}

func BenchmarkRequestBodyBytes_PastCaptureLimit(b *testing.B) {
	reqBody := []byte(largeChatBody())
	b.ReportAllocs()
	b.SetBytes(int64(len(reqBody)))
	for b.Loop() {
		// Building the request is not what is measured.
		b.StopTimer()
		c := largeBodyTestContext(b, bytes.NewReader(reqBody))
		b.StartTimer()
		// One request reads its body several times: tag stripping, model
		// validation, then the handler's decode.
		for range 3 {
			body, err := requestBodyBytes(c)
			if err != nil || len(body) != len(reqBody) {
				b.Fatalf("requestBodyBytes() = %d bytes, %v", len(body), err)
			}
		}
	}
}

func TestReadRequestBody(t *testing.T) {
	small := []byte("0123456789")
	large := bytes.Repeat([]byte("x"), 2*maxRequestBodyPresize+3)
	errBroken := errors.New("broken pipe")
	tests := []struct {
		name          string
		reader        io.Reader
		contentLength int64
		want          []byte
		wantErr       error
		wantExactCap  bool
	}{
		// net/http reports EOF with the last bytes of a Content-Length body.
		{name: "declared length, EOF with data", reader: iotest.DataErrReader(bytes.NewReader(small)), contentLength: 10, want: small, wantExactCap: true},
		{name: "declared length, EOF after data", reader: bytes.NewReader(small), contentLength: 10, want: small, wantExactCap: true},
		{name: "past the pre-size cap", reader: iotest.DataErrReader(bytes.NewReader(large)), contentLength: int64(len(large)), want: large, wantExactCap: true},
		{name: "body longer than declared", reader: bytes.NewReader(small), contentLength: 4, want: small},
		{name: "body shorter than declared", reader: bytes.NewReader(small), contentLength: 20, want: small},
		{name: "unknown length", reader: bytes.NewReader(small), contentLength: -1, want: small},
		{name: "read error keeps the bytes read", reader: io.MultiReader(bytes.NewReader(small), iotest.ErrReader(errBroken)), contentLength: 20, want: small, wantErr: errBroken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readRequestBody(tt.reader, tt.contentLength)
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.want, got)
			if tt.wantExactCap {
				assert.Equal(t, len(got), cap(got), "a body of the declared length is retained without spare capacity")
			}
		})
	}
}

// The first read of a body that was not captured inline: the session
// middleware or the handler reads all of it into one buffer.
func BenchmarkRequestBodyBytes_FirstRead(b *testing.B) {
	const envelope = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":""}]}`
	for _, size := range []int{1 << 10, 1 << 20} {
		reqBody := []byte(strings.Replace(envelope, `""`, `"`+strings.Repeat("x", size-len(envelope))+`"`, 1))
		b.Run(strconv.Itoa(size)+"B", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(reqBody)))
			for b.Loop() {
				// Building the request is not what is measured.
				b.StopTimer()
				c := largeBodyTestContext(b, bytes.NewReader(reqBody))
				b.StartTimer()
				body, err := requestBodyBytes(c)
				if err != nil || len(body) != len(reqBody) {
					b.Fatalf("requestBodyBytes() = %d bytes, %v", len(body), err)
				}
			}
		})
	}
}
