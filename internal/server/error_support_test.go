package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

func TestHandleError_RendersDialectSpecificEnvelope(t *testing.T) {
	tests := []struct {
		name          string
		path          string
		wantAnthropic bool
	}{
		{name: "anthropic dialect", path: "/v1/messages", wantAnthropic: true},
		{name: "anthropic count_tokens", path: "/v1/messages/count_tokens", wantAnthropic: true},
		{name: "openai dialect", path: "/v1/chat/completions", wantAnthropic: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := echotest.Post(t, tc.path, nil)

			_ = handleError(c, core.NewInvalidRequestError("bad input", nil))

			require.Equal(t, http.StatusBadRequest, rec.Code)

			body := echotest.Decode[map[string]any](t, rec)

			// Anthropic envelope: {"type":"error","error":{...}}.
			// OpenAI envelope:    {"error":{...}} with no top-level "type".
			if tc.wantAnthropic {
				assert.Equal(t, "error", body["type"], "expected Anthropic envelope, got %v", body)

				errObj, _ := body["error"].(map[string]any)
				assert.Equal(t, "invalid_request_error", errObj["type"])
			} else {
				_, hasType := body["type"]
				assert.False(t, hasType, "expected OpenAI envelope without top-level type, got %v", body)
				_, hasErr := body["error"]
				assert.True(t, hasErr, "expected OpenAI error envelope, got %v", body)
			}
		})
	}
}

func TestHandleError_LogsClientErrorsAtWarnLevel(t *testing.T) {
	var buf bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(original)
	})

	c, rec := echotest.Post(t, "/v1/chat/completions", nil)
	c.SetRequest(c.Request().WithContext(core.WithRequestID(c.Request().Context(), "warn-req-123")))
	err := handleError(c, core.NewInvalidRequestError("unsupported model: nope", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	logOutput := buf.String()
	require.Contains(t, logOutput, `"level":"WARN"`)
	require.Contains(t, logOutput, `"msg":"request failed"`)
	require.Contains(t, logOutput, `"request_id":"warn-req-123"`)
	require.Contains(t, logOutput, `"message":"unsupported model: nope"`)
}

func TestHandleError_LogsServerErrorsAtErrorLevel(t *testing.T) {
	var buf bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(original)
	})

	c, rec := echotest.Post(t, "/v1/chat/completions", nil)
	c.SetRequest(c.Request().WithContext(core.WithRequestID(c.Request().Context(), "error-req-456")))

	upstreamErr := errors.New("upstream timed out")
	err := handleError(c, core.NewProviderError("openai", http.StatusGatewayTimeout, "provider timeout", upstreamErr))
	require.NoError(t, err)
	require.Equal(t, http.StatusGatewayTimeout, rec.Code)

	logOutput := buf.String()
	require.Contains(t, logOutput, `"level":"ERROR"`)
	require.Contains(t, logOutput, `"provider":"openai"`)
	require.Contains(t, logOutput, `"request_id":"error-req-456"`)
	require.Contains(t, logOutput, `"message":"provider timeout"`)
}

func TestHandleError_EnrichesRequestLogEntryWithGatewayErrorCode(t *testing.T) {
	c, rec := echotest.Post(t, "/v1/chat/completions", nil)
	entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
	c.Set(string(requestlog.LogEntryKey), entry)

	err := core.NewRateLimitError("budget", "budget exceeded").WithCode("budget_exceeded")
	handleErr := handleError(c, err)
	require.NoError(t, handleErr)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, string(core.ErrorTypeRateLimit), entry.ErrorType)
	require.Equal(t, "budget exceeded", entry.Data.ErrorMessage)
	require.Equal(t, "budget_exceeded", entry.Data.ErrorCode)
}

func TestHandleError_ClassifiesClientCancellation(t *testing.T) {
	tests := []struct {
		name          string
		path          string
		cancelRequest bool
		err           error
		wantStatus    int
		wantErrorType string
	}{
		{
			name:          "raw cancellation after client disconnect",
			path:          "/v1/chat/completions",
			cancelRequest: true,
			err:           fmt.Errorf("send request: %w", context.Canceled),
			wantStatus:    statusClientClosedRequest,
			wantErrorType: "client_disconnected",
		},
		{
			name:          "gateway error wrapping cancellation after client disconnect",
			path:          "/v1/chat/completions",
			cancelRequest: true,
			err:           core.NewProviderError("openai", http.StatusBadGateway, "upstream failed", context.Canceled),
			wantStatus:    statusClientClosedRequest,
			wantErrorType: "client_disconnected",
		},
		{
			name:          "anthropic dialect after client disconnect",
			path:          "/v1/messages",
			cancelRequest: true,
			err:           context.Canceled,
			wantStatus:    statusClientClosedRequest,
			wantErrorType: "client_disconnected",
		},
		{
			name:          "cancellation while the client is still connected",
			path:          "/v1/chat/completions",
			err:           context.Canceled,
			wantStatus:    http.StatusInternalServerError,
			wantErrorType: string(core.ErrorTypeProvider),
		},
		{
			name:          "provider failure racing a client disconnect",
			path:          "/v1/chat/completions",
			cancelRequest: true,
			err:           core.NewProviderError("openai", http.StatusBadGateway, "upstream failed", errors.New("bad gateway")),
			wantStatus:    http.StatusBadGateway,
			wantErrorType: string(core.ErrorTypeProvider),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := echotest.Post(t, tc.path, nil)
			entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
			c.Set(string(requestlog.LogEntryKey), entry)
			if tc.cancelRequest {
				ctx, cancel := context.WithCancel(c.Request().Context())
				cancel()
				c.SetRequest(c.Request().WithContext(ctx))
			}

			require.NoError(t, handleError(c, tc.err))

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantErrorType, entry.ErrorType)
		})
	}
}

func TestHandleError_RequestLogMiddlewareRecordsClientCancellationStatus(t *testing.T) {
	logger := &capturingRequestLogger{config: requestlog.Config{Enabled: true}}
	c, rec := echotest.Post(t, "/v1/chat/completions", nil)
	ctx, cancel := context.WithCancel(c.Request().Context())
	cancel()
	c.SetRequest(c.Request().WithContext(ctx))

	handler := requestlog.Middleware(logger)(func(c *echo.Context) error {
		return handleError(c, fmt.Errorf("send request: %w", context.Canceled))
	})

	require.NoError(t, handler(c))
	require.Len(t, logger.entries, 1)
	entry := logger.entries[0]
	assert.Equal(t, statusClientClosedRequest, rec.Code)
	assert.Equal(t, statusClientClosedRequest, entry.StatusCode)
	assert.Equal(t, "client_disconnected", entry.ErrorType)
}

func TestHandleRouteNotFound_AnthropicDialect(t *testing.T) {
	c, rec := echotest.Post(t, "/v1/messages/batches", nil, echotest.WithHeader("anthropic-version", "2023-06-01"))
	err := handleRouteNotFound(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, rec.Code)

	body := echotest.Decode[struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}](t, rec)
	assert.Equal(t, "error", body.Type)
	assert.Equal(t, "not_found_error", body.Error.Type, "envelope = %+v, want anthropic error envelope", body)
	assert.Contains(t, body.Error.Message, "/v1/messages/batches")
}

func TestHandleRouteNotFound_OpenAIDialect(t *testing.T) {
	c, rec := echotest.Get(t, "/v1/does-not-exist")
	err := handleRouteNotFound(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, rec.Code)

	body := echotest.Decode[struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}](t, rec)
	assert.Equal(t, "not_found_error", body.Error.Type, "envelope = %s, want OpenAI error envelope with not_found_error", rec.Body.String())
}

func TestHandleError_RecordsUpstreamProviderOfError(t *testing.T) {
	c, rec := echotest.Post(t, "/v1/chat/completions", nil)
	entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
	c.Set(string(requestlog.LogEntryKey), entry)

	upstream := core.ParseProviderError("openai", http.StatusUnauthorized, []byte(`{"error":{"message":"Incorrect API key provided"}}`), nil)
	handleErr := handleError(c, upstream)
	require.NoError(t, handleErr)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, string(core.ErrorTypeAuthentication), entry.ErrorType)
	require.Equal(t, "openai", entry.Data.ErrorProvider)

	body := echotest.Decode[map[string]any](t, rec)

	errorData, _ := body["error"].(map[string]any)
	require.Equal(t, "openai", errorData["provider"])

	// The gateway's own authentication failure names no provider.
	c, rec = echotest.Post(t, "/v1/chat/completions", nil)
	entry = &requestlog.LogEntry{Data: &requestlog.LogData{}}
	c.Set(string(requestlog.LogEntryKey), entry)
	handleErr = handleError(c, core.NewAuthenticationError("", "invalid API key"))
	require.NoError(t, handleErr)
	require.Empty(t, entry.Data.ErrorProvider)
	assert.NotContains(t, rec.Body.String(), `"provider"`)
}

func TestGatewayErrorHandler_RendersCanonicalEnvelope(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantType    string
		wantMessage string
	}{
		{
			name:       "recovered panic",
			err:        errors.New("runtime error: invalid memory address"),
			wantStatus: http.StatusInternalServerError,
			wantType:   "internal_error",
		},
		{
			name:       "unencodable response body",
			err:        &json.UnsupportedValueError{Str: "+Inf"},
			wantStatus: http.StatusInternalServerError,
			wantType:   "internal_error",
		},
		{
			name:       "echo client error keeps its status",
			err:        echo.NewHTTPError(http.StatusMethodNotAllowed, "Method Not Allowed"),
			wantStatus: http.StatusMethodNotAllowed,
			wantType:   "invalid_request_error",
		},
		{
			name:       "middleware sentinel keeps its status",
			err:        echo.ErrStatusRequestEntityTooLarge,
			wantStatus: http.StatusRequestEntityTooLarge,
			wantType:   "invalid_request_error",
		},
		{
			// echo's Decompress middleware answers 500 with err.Error(); a
			// message describing gateway internals must not reach the client.
			name:        "echo server error stays opaque",
			err:         echo.NewHTTPError(http.StatusInternalServerError, "dial tcp 10.0.0.1:5432: connection refused"),
			wantStatus:  http.StatusInternalServerError,
			wantType:    "internal_error",
			wantMessage: "an unexpected error occurred",
		},
		{
			name:       "gateway error passes through",
			err:        core.NewNotFoundError("no such model"),
			wantStatus: http.StatusNotFound,
			wantType:   "not_found_error",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := echotest.Get(t, "/admin/virtual-models")

			gatewayErrorHandler(c, tc.err)

			require.Equal(t, tc.wantStatus, rec.Code)

			body := echotest.Decode[struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}](t, rec)
			assert.Equal(t, tc.wantType, body.Error.Type, "error type = %q, want %q (body %s)", body.Error.Type, tc.wantType, rec.Body.String())
			assert.NotEmpty(t, body.Error.Message, "error message is empty, body %s", rec.Body.String())

			if tc.wantMessage != "" {
				assert.Equal(t, tc.wantMessage, body.Error.Message)
			}
		})
	}
}

func TestGatewayErrorHandler_LogsPanicWithStackAndRoute(t *testing.T) {
	var buf bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(original) })

	e := echo.NewWithConfig(echo.Config{HTTPErrorHandler: gatewayErrorHandler})
	e.Use(middleware.Recover())
	e.GET("/admin/virtual-models", func(*echo.Context) error {
		panic("listing blew up")
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/virtual-models", nil)
	req = req.WithContext(core.WithRequestID(req.Context(), "panic-req-1"))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), `"type":"internal_error"`)

	logOutput := buf.String()
	for _, want := range []string{`"level":"ERROR"`, `"path":"/admin/virtual-models"`, `"request_id":"panic-req-1"`, `"panic":"listing blew up"`, `"stack":"goroutine `} {
		assert.Contains(t, logOutput, want)
	}
	assert.NotContains(t, logOutput, "PANIC RECOVER", "panic value and stack should be separate attributes, not one error string")
}

func TestGatewayErrorHandler_LeavesCommittedResponseAlone(t *testing.T) {
	var buf bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(original) })

	c, rec := echotest.Get(t, "/v1/chat/completions")
	err := c.String(http.StatusOK, "streamed")
	require.NoError(t, err)

	gatewayErrorHandler(c, errors.New("failed after the first chunk"))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "streamed", rec.Body.String())

	// The response is untouchable, but the operator still needs to know.
	require.Contains(t, buf.String(), "failed after the first chunk")
}

// A failure after the response started is a broken relay, not a gateway 500:
// a client that hung up is routine, anything else is a warning, and only a
// panic is still an error. The request log entry is already queued for writing by
// then, so a relay failure is logged without touching it.
func TestGatewayErrorHandler_ClassifiesFailuresOnCommittedResponses(t *testing.T) {
	tests := []struct {
		name               string
		cancelRequest      bool
		err                error
		wantLevel          string
		wantLogType        string
		wantRequestLogType string
	}{
		{
			name:          "client hung up",
			cancelRequest: true,
			err:           context.Canceled,
			wantLevel:     "DEBUG",
			wantLogType:   "client_disconnected",
		},
		{
			name:        "client connection broke on a write",
			err:         &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE},
			wantLevel:   "DEBUG",
			wantLogType: "client_disconnected",
		},
		{
			name:        "provider connection reset while reading",
			err:         &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
			wantLevel:   "WARN",
			wantLogType: "stream_error",
		},
		{
			name:        "provider body cut short",
			err:         io.ErrUnexpectedEOF,
			wantLevel:   "WARN",
			wantLogType: "stream_error",
		},
		{
			name:               "panic",
			err:                &middleware.PanicStackError{Err: errors.New("relay blew up"), Stack: []byte("goroutine 1")},
			wantLevel:          "ERROR",
			wantLogType:        string(core.ErrorTypeInternal),
			wantRequestLogType: string(core.ErrorTypeInternal),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			original := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(original) })

			c, rec := echotest.Post(t, "/v1/messages", nil)
			entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
			c.Set(string(requestlog.LogEntryKey), entry)
			if tc.cancelRequest {
				ctx, cancel := context.WithCancel(c.Request().Context())
				cancel()
				c.SetRequest(c.Request().WithContext(ctx))
			}
			require.NoError(t, c.String(http.StatusOK, "partial"))

			gatewayErrorHandler(c, tc.err)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "partial", rec.Body.String())
			assert.Equal(t, tc.wantRequestLogType, entry.ErrorType)
			assert.Equal(t, 1, strings.Count(logs.String(), `"level":`), logs.String())
			assert.Contains(t, logs.String(), `"level":"`+tc.wantLevel+`"`)
			assert.Contains(t, logs.String(), `"`+tc.wantLogType+`"`)
		})
	}
}

// The direct gatewayErrorHandler tests stub the error; this one drives the real
// server so the goccy serializer, echo's dispatch and the handler are all in
// the path — the shape that produced the opaque 500 in #881.
// echo's default request logger delivers an escaped error twice; it is handled
// once. A different error or a panic that follows on the same request is still
// reported, and a panic delivered twice is reported once.
func TestGatewayErrorHandler_HandlesARepeatedErrorOnce(t *testing.T) {
	var logs bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(original) })

	c, rec := echotest.Post(t, "/v1/messages", nil)
	require.NoError(t, c.String(http.StatusOK, "partial"))

	relayErr := io.ErrUnexpectedEOF
	gatewayErrorHandler(c, relayErr)
	gatewayErrorHandler(c, relayErr)
	assert.Equal(t, 1, strings.Count(logs.String(), `"msg":"response terminated abnormally"`), logs.String())

	gatewayErrorHandler(c, errors.New("cleanup failed"))
	assert.Contains(t, logs.String(), `"error":"cleanup failed"`)

	panicErr := &middleware.PanicStackError{Err: errors.New("middleware blew up"), Stack: []byte("goroutine 1")}
	gatewayErrorHandler(c, panicErr)
	gatewayErrorHandler(c, panicErr)

	assert.Equal(t, 1, strings.Count(logs.String(), `"panic":"middleware blew up"`), logs.String())
	assert.Contains(t, logs.String(), `"stack":"goroutine 1"`)
	assert.Equal(t, "partial", rec.Body.String())
}

// uncomparableError is an error value Go cannot compare with ==.
type uncomparableError []string

func (e uncomparableError) Error() string { return strings.Join(e, "; ") }

// An extension may return an error value that cannot be compared; telling it
// apart from the previous error must not panic.
func TestGatewayErrorHandler_ToleratesUncomparableErrors(t *testing.T) {
	c, rec := echotest.Post(t, "/v1/chat/completions", nil)
	err := struct{ error }{uncomparableError{"first", "second"}}

	gatewayErrorHandler(c, err)
	require.NotPanics(t, func() { gatewayErrorHandler(c, err) })

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestGatewayErrorHandler_UnencodableResponseThroughRealServer(t *testing.T) {
	logs := &bytes.Buffer{}
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(original) })

	// A year beyond 9999 is what time.Time refuses to marshal, which is how one
	// stored row turned a whole admin listing into a 500.
	type row struct {
		CreatedAt time.Time `json:"created_at"`
	}
	srv := New(&mockProvider{}, nil)
	srv.echo.GET("/admin/rows", func(c *echo.Context) error {
		return c.JSON(http.StatusOK, []row{{CreatedAt: time.Unix(1<<40, 0).UTC()}})
	})

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/rows", nil))

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

	body := echotest.Decode[struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}](t, rec)
	require.Equal(t, "internal_error", body.Error.Type)
	require.Equal(t, "an unexpected error occurred", body.Error.Message, "error = %+v, want the canonical internal_error envelope", body.Error)
	assert.NotContains(t, rec.Body.String(), "year outside", "serializer detail leaked to the client")
	assert.Contains(t, logs.String(), "year outside of range")
}

func TestGatewayErrorHandler_FinalizesHeadersAndRequestLog(t *testing.T) {
	c, rec := echotest.Post(t, "/v1/chat/completions", nil)
	entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
	c.Set(string(requestlog.LogEntryKey), entry)

	gatewayErrorHandler(c, &gatewayErrorWithResponseHeaders{
		GatewayError: core.NewRateLimitError("budget", "budget exceeded").WithCode("budget_exceeded"),
		headers:      http.Header{"Retry-After": []string{"30"}},
	})

	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "30", rec.Header().Get("Retry-After"))
	assert.Equal(t, string(core.ErrorTypeRateLimit), entry.ErrorType)
	assert.Equal(t, "budget_exceeded", entry.Data.ErrorCode)
}

func TestGatewayErrorHandler_KeepsTheOriginalLoggedError(t *testing.T) {
	c, _ := echotest.Post(t, "/v1/chat/completions", nil)
	entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
	c.Set(string(requestlog.LogEntryKey), entry)

	// handleError records the real cause and returns its own write failure,
	// which then escapes here; that follow-up must not overwrite the cause.
	err := handleError(c, core.NewNotFoundError("no such model"))
	require.NoError(t, err)

	gatewayErrorHandler(c, errors.New("writing the error response failed"))

	assert.Equal(t, string(core.ErrorTypeNotFound), entry.ErrorType)
	assert.Equal(t, "no such model", entry.Data.ErrorMessage)
}

func TestHandleError_ForwardsUpstreamRetryAfterOnly(t *testing.T) {
	httpDate := "Wed, 21 Oct 2026 07:28:00 GMT"
	tests := []struct {
		name            string
		path            string
		statusCode      int
		upstreamHeaders http.Header
		wantRetryAfter  string
	}{
		{
			name:       "429 integer seconds on OpenAI dialect",
			path:       "/v1/chat/completions",
			statusCode: http.StatusTooManyRequests,
			upstreamHeaders: http.Header{
				"Retry-After":      {"60"},
				"Set-Cookie":       {"session=secret"},
				"X-Upstream-Debug": {"internal"},
			},
			wantRetryAfter: "60",
		},
		{
			name:            "429 zero seconds",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {"0"}},
			wantRetryAfter:  "0",
		},
		{
			name:            "429 HTTP-date on Anthropic dialect",
			path:            "/v1/messages",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {httpDate}},
			wantRetryAfter:  httpDate,
		},
		{
			name:            "429 fractional seconds rounded up to RFC integer seconds",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {"1.5"}},
			wantRetryAfter:  "2",
		},
		{
			name:            "429 tiny fractional tail preserves precision",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {"1.0000000000000001"}},
			wantRetryAfter:  "2",
		},
		{
			name:            "429 retry-after-ms zero forwarded as 0",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After-Ms": {"0"}},
			wantRetryAfter:  "0",
		},
		{
			name:            "429 retry-after-ms converted to ceiling seconds",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After-Ms": {"1500"}},
			wantRetryAfter:  "2",
		},
		{
			name:            "429 retry-after-ms tiny fractional tail preserves precision",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After-Ms": {"1000.00000000000001"}},
			wantRetryAfter:  "2",
		},
		{
			name:            "429 sub-second retry-after-ms rounds up to 1",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After-Ms": {"250"}},
			wantRetryAfter:  "1",
		},
		{
			name:            "Retry-After takes precedence over Retry-After-Ms",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {"45"}, "Retry-After-Ms": {"1500"}},
			wantRetryAfter:  "45",
		},
		{
			name:            "503 forwards Retry-After",
			path:            "/v1beta/models/gemini-2.5-flash:generateContent",
			statusCode:      http.StatusServiceUnavailable,
			upstreamHeaders: http.Header{"Retry-After": {"15"}},
			wantRetryAfter:  "15",
		},
		{
			name:            "600 does not forward Retry-After",
			path:            "/v1/chat/completions",
			statusCode:      600,
			upstreamHeaders: http.Header{"Retry-After": {"60"}},
			wantRetryAfter:  "",
		},
		{
			name:            "400 does not forward Retry-After",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusBadRequest,
			upstreamHeaders: http.Header{"Retry-After": {"60"}},
			wantRetryAfter:  "",
		},
		{
			name:            "invalid Retry-After is ignored",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {"soon"}},
			wantRetryAfter:  "",
		},
		{
			name:            "negative Retry-After is ignored",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {"-5"}},
			wantRetryAfter:  "",
		},
		{
			name:            "underscore Retry-After is ignored",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {"1_000"}},
			wantRetryAfter:  "",
		},
		{
			name:            "NaN Retry-After is ignored",
			path:            "/v1/chat/completions",
			statusCode:      http.StatusTooManyRequests,
			upstreamHeaders: http.Header{"Retry-After": {"NaN"}},
			wantRetryAfter:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := echotest.Post(t, tc.path, nil)
			err := core.NewProviderError("openai", tc.statusCode, "upstream error", nil)
			err.ResponseHeaders = tc.upstreamHeaders

			require.NoError(t, handleError(c, err))
			assert.Equal(t, tc.statusCode, rec.Code)
			assert.Equal(t, tc.wantRetryAfter, rec.Header().Get("Retry-After"))
			assert.Empty(t, rec.Header().Get("Set-Cookie"))
			assert.Empty(t, rec.Header().Get("X-Upstream-Debug"))
		})
	}
}

func TestHandleError_ExplicitResponseHeaderRetryAfterTakesPrecedence(t *testing.T) {
	c, rec := echotest.Post(t, "/v1/chat/completions", nil)
	gatewayErr := core.NewRateLimitError("openai", "rate limited")
	gatewayErr.ResponseHeaders = http.Header{"Retry-After": {"90"}}

	wrapped := &gatewayErrorWithResponseHeaders{
		GatewayError: gatewayErr,
		headers:      http.Header{"Retry-After": {"12"}},
	}

	require.NoError(t, handleError(c, wrapped))
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "12", rec.Header().Get("Retry-After"))
}
