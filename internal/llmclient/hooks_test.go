package llmclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestJoinHooksChainsCallbacks(t *testing.T) {
	var order []string
	type ctxKey string

	first := Hooks{
		OnRequestStart: func(ctx context.Context, _ RequestInfo) context.Context {
			order = append(order, "start-1")
			return context.WithValue(ctx, ctxKey("first"), true)
		},
		OnAttemptStart: func(_ context.Context, _ RequestInfo) {
			order = append(order, "attempt-start-1")
		},
		OnAttemptEnd: func(_ context.Context, _ ResponseInfo) {
			order = append(order, "attempt-end-1")
		},
		OnRequestEnd: func(_ context.Context, _ ResponseInfo) {
			order = append(order, "end-1")
		},
		OnStreamFirstChunk: func(_ context.Context, _ ResponseInfo) {
			order = append(order, "chunk-1")
		},
		OnStreamClose: func(_ context.Context, _ StreamCloseInfo) {
			order = append(order, "close-1")
		},
		OnEmptyResponse: func(_ context.Context, _ EmptyResponseInfo) {
			order = append(order, "empty-1")
		},
	}
	second := Hooks{
		OnRequestStart: func(ctx context.Context, _ RequestInfo) context.Context {
			order = append(order, "start-2")
			assert.Equal(t, true, ctx.Value(ctxKey("first")))
			return ctx
		},
		OnAttemptStart: func(_ context.Context, _ RequestInfo) {
			order = append(order, "attempt-start-2")
		},
		OnAttemptEnd: func(_ context.Context, _ ResponseInfo) {
			order = append(order, "attempt-end-2")
		},
		OnRequestEnd: func(_ context.Context, _ ResponseInfo) {
			order = append(order, "end-2")
		},
		OnStreamFirstChunk: func(_ context.Context, _ ResponseInfo) {
			order = append(order, "chunk-2")
		},
		OnStreamClose: func(_ context.Context, _ StreamCloseInfo) {
			order = append(order, "close-2")
		},
		OnEmptyResponse: func(_ context.Context, _ EmptyResponseInfo) {
			order = append(order, "empty-2")
		},
	}

	joined := JoinHooks(first, Hooks{}, second)
	ctx := joined.OnRequestStart(t.Context(), RequestInfo{})
	joined.OnAttemptStart(ctx, RequestInfo{})
	joined.OnAttemptEnd(ctx, ResponseInfo{})
	joined.OnRequestEnd(ctx, ResponseInfo{})
	joined.OnStreamFirstChunk(ctx, ResponseInfo{})
	joined.OnStreamClose(ctx, StreamCloseInfo{})
	joined.OnEmptyResponse(ctx, EmptyResponseInfo{})

	want := []string{
		"start-1", "start-2",
		"attempt-start-1", "attempt-start-2",
		"attempt-end-1", "attempt-end-2",
		"end-1", "end-2",
		"chunk-1", "chunk-2",
		"close-1", "close-2",
		"empty-1", "empty-2",
	}
	require.Equal(t, want, order)
}

func TestJoinHooksEmpty(t *testing.T) {
	joined := JoinHooks(Hooks{}, Hooks{})
	require.Nil(t, joined.OnRequestStart)
	require.Nil(t, joined.OnRequestEnd)
	require.Nil(t, joined.OnStreamFirstChunk)
	require.Nil(t, joined.OnEmptyResponse)
}

func TestJoinHooksSingleReusesCallback(t *testing.T) {
	called := 0
	only := Hooks{OnRequestEnd: func(context.Context, ResponseInfo) { called++ }}
	joined := JoinHooks(Hooks{}, only)
	require.Nil(t, joined.OnRequestStart)

	joined.OnRequestEnd(t.Context(), ResponseInfo{})
	require.Equal(t, 1, called)
}

func TestParseRetryAfter(t *testing.T) {
	t.Run("seconds header", func(t *testing.T) {
		err := core.NewProviderError("openai", http.StatusTooManyRequests, "rate limit", nil)
		err.ResponseHeaders = http.Header{"Retry-After": []string{"12"}}
		assert.Equal(t, 12*time.Second, parseRetryAfter(err))
	})
	t.Run("rate limit reset duration header", func(t *testing.T) {
		err := core.NewProviderError("openai", http.StatusTooManyRequests, "rate limit", nil)
		err.ResponseHeaders = http.Header{"X-Ratelimit-Reset-Requests": []string{"2.5s"}}
		assert.Equal(t, 2500*time.Millisecond, parseRetryAfter(err))
	})
	t.Run("nil error returns zero", func(t *testing.T) {
		assert.Zero(t, parseRetryAfter(nil))
	})
}

func TestAttemptHooksSkipBuildErrorsAndCarryPassthroughStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/rate-limit") {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"slow down"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"ok\":true}\n\n"))
	}))
	defer server.Close()

	var attemptStarts int
	var attemptEnds []ResponseInfo
	var streamCloses []StreamCloseInfo

	cfg := DefaultConfig("test-prov", server.URL)
	cfg.Retry.MaxRetries = 0
	cfg.Hooks = Hooks{
		OnAttemptStart: func(_ context.Context, _ RequestInfo) {
			attemptStarts++
		},
		OnAttemptEnd: func(_ context.Context, info ResponseInfo) {
			attemptEnds = append(attemptEnds, info)
		},
		OnStreamClose: func(_ context.Context, info StreamCloseInfo) {
			streamCloses = append(streamCloses, info)
		},
	}
	client := New(cfg, nil)

	// 1. Local request-build error (missing HTTP method) must not emit OnAttemptStart or OnAttemptEnd.
	_, err := client.DoRaw(t.Context(), Request{Endpoint: "/chat/completions"})
	require.Error(t, err)
	assert.Zero(t, attemptStarts)
	assert.Empty(t, attemptEnds)

	_, err = client.DoStreamResponse(t.Context(), Request{Endpoint: "/chat/completions"})
	require.Error(t, err)
	assert.Zero(t, attemptStarts)
	assert.Empty(t, attemptEnds)

	_, err = client.DoPassthrough(t.Context(), Request{Endpoint: "/chat/completions", Stream: true})
	require.Error(t, err)
	assert.Zero(t, attemptStarts)
	assert.Empty(t, attemptEnds)

	// 2. Streaming DoPassthrough 429 preserves Stream=true and RetryAfter on OnAttemptEnd.
	resp, err := client.DoPassthrough(t.Context(), Request{
		Method:   http.MethodPost,
		Endpoint: "/rate-limit",
		Stream:   true,
	})
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, 1, attemptStarts)
	require.Len(t, attemptEnds, 1)
	assert.True(t, attemptEnds[0].Stream)
	assert.Equal(t, http.StatusTooManyRequests, attemptEnds[0].StatusCode)
	assert.Equal(t, 7*time.Second, attemptEnds[0].RetryAfter)

	// 3. Streaming 200 triggers OnStreamClose on terminal EOF Read even before Close().
	var outCounter atomic.Int64
	outCounter.Store(42)
	ctx := core.WithStreamOutputTokens(t.Context(), &outCounter)
	streamResp, err := client.DoPassthrough(ctx, Request{
		Method:   http.MethodPost,
		Endpoint: "/stream",
		Stream:   true,
	})
	require.NoError(t, err)
	buf := make([]byte, 256)
	for {
		_, readErr := streamResp.Body.Read(buf)
		if readErr != nil {
			break
		}
	}
	require.Len(t, streamCloses, 1)
	assert.Equal(t, 42, streamCloses[0].OutputTokens)
	_ = streamResp.Body.Close()
	require.Len(t, streamCloses, 1, "OnStreamClose must fire at most once")
}
