package llmclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func retryWaitTestClient(baseURL string) *Client {
	config := DefaultConfig("test", baseURL)
	config.Retry.MaxRetries = 2
	config.Retry.InitialBackoff = 10 * time.Millisecond
	config.Retry.BackoffFactor = 2
	config.Retry.MaxBackoff = time.Second
	config.Retry.JitterFactor = 0
	return New(config, nil)
}

func TestRetryDelay(t *testing.T) {
	client := retryWaitTestClient("http://test.com")

	tests := []struct {
		name      string
		attempt   int
		hint      time.Duration
		deadline  time.Duration // 0: no deadline
		wantWait  time.Duration
		wantRetry bool
	}{
		{name: "no hint uses backoff", attempt: 2, wantWait: 20 * time.Millisecond, wantRetry: true},
		{name: "backoff longer than hint wins", attempt: 2, hint: 5 * time.Millisecond, wantWait: 20 * time.Millisecond, wantRetry: true},
		{name: "hint longer than backoff wins", attempt: 1, hint: 300 * time.Millisecond, wantWait: 300 * time.Millisecond, wantRetry: true},
		{name: "hint equal to max backoff is honored", attempt: 1, hint: time.Second, wantWait: time.Second, wantRetry: true},
		{name: "hint beyond max backoff stops retrying", attempt: 1, hint: time.Minute, wantRetry: false},
		{name: "wait beyond deadline stops retrying", attempt: 1, hint: 300 * time.Millisecond, deadline: 100 * time.Millisecond, wantRetry: false},
		{name: "backoff beyond deadline stops retrying", attempt: 2, deadline: 5 * time.Millisecond, wantRetry: false},
		{name: "wait within deadline retries", attempt: 1, hint: 50 * time.Millisecond, deadline: time.Minute, wantWait: 50 * time.Millisecond, wantRetry: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.deadline)
				defer cancel()
			}
			wait, retry := client.retryDelay(ctx, tt.attempt, tt.hint)
			assert.Equal(t, tt.wantRetry, retry)
			assert.Equal(t, tt.wantWait, wait)
		})
	}
}

func TestRetryDelay_JitterOnlyDelaysPastHint(t *testing.T) {
	config := DefaultConfig("test", "http://test.com")
	config.Retry.InitialBackoff = time.Millisecond
	config.Retry.MaxBackoff = time.Second
	config.Retry.JitterFactor = 0.5
	client := New(config, nil)

	for range 100 {
		wait, retry := client.retryDelay(context.Background(), 1, 800*time.Millisecond)
		require.True(t, retry)
		assert.GreaterOrEqual(t, wait, 800*time.Millisecond)
		assert.LessOrEqual(t, wait, time.Second, "jitter must not push the wait past max backoff")
	}
}

func TestNextRetry_StopsWithoutDelayForProbeAndLastAttempt(t *testing.T) {
	client := retryWaitTestClient("http://test.com")

	_, retry := client.nextRetry(context.Background(), requestScope{halfOpenProbe: true}, 0, 3, 0)
	assert.False(t, retry, "a half-open probe is never retried")

	_, retry = client.nextRetry(context.Background(), requestScope{}, 2, 3, 0)
	assert.False(t, retry, "the last attempt is never retried")

	wait, retry := client.nextRetry(context.Background(), requestScope{}, 0, 3, 0)
	assert.True(t, retry)
	assert.Equal(t, 10*time.Millisecond, wait, "the first retry uses the first backoff")
}

func TestRetryWaitHint(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		headers http.Header
		want    time.Duration
	}{
		{name: "no headers", status: http.StatusTooManyRequests, want: 0},
		{name: "retry-after seconds", status: http.StatusServiceUnavailable, headers: http.Header{"Retry-After": {"3"}}, want: 3 * time.Second},
		{name: "retry-after-ms wins over retry-after", status: http.StatusTooManyRequests, headers: http.Header{"Retry-After": {"3"}, "Retry-After-Ms": {"1500"}}, want: 1500 * time.Millisecond},
		{name: "invalid retry-after-ms falls back to retry-after", status: http.StatusTooManyRequests, headers: http.Header{"Retry-After": {"3"}, "Retry-After-Ms": {"soon"}}, want: 3 * time.Second},
		{name: "explicit wait wins over reset headers", status: http.StatusTooManyRequests, headers: http.Header{"Retry-After": {"2"}, "X-Ratelimit-Reset-Requests": {"20s"}}, want: 2 * time.Second},
		{name: "reset headers ignored for non-429", status: http.StatusServiceUnavailable, headers: http.Header{"X-Ratelimit-Reset-Requests": {"20s"}}, want: 0},
		{
			name:   "exhausted token window",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"X-Ratelimit-Remaining-Requests": {"42"}, "X-Ratelimit-Reset-Requests": {"20s"},
				"X-Ratelimit-Remaining-Tokens": {"0"}, "X-Ratelimit-Reset-Tokens": {"2s"},
			},
			want: 2 * time.Second,
		},
		{
			name:   "exhausted request window",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"X-Ratelimit-Remaining-Requests": {"0"}, "X-Ratelimit-Reset-Requests": {"5s"},
				"X-Ratelimit-Remaining-Tokens": {"900"}, "X-Ratelimit-Reset-Tokens": {"40s"},
			},
			want: 5 * time.Second,
		},
		{
			name:    "no window reported exhausted uses the later reset",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"X-Ratelimit-Reset-Requests": {"1s"}, "X-Ratelimit-Reset-Tokens": {"6s"}},
			want:    6 * time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, retryWaitHint(tt.status, tt.headers))
		})
	}
}

func TestRetryWaitHint_HTTPDate(t *testing.T) {
	at := time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat)
	got := retryWaitHint(http.StatusTooManyRequests, http.Header{"Retry-After": {at}})
	assert.Greater(t, got, 8*time.Second)
	assert.LessOrEqual(t, got, 10*time.Second)
}

// rateLimitedServer answers 429 with Retry-After: retryAfter for the first `limited`
// requests and 200 afterwards, recording when each request arrived.
func rateLimitedServer(t *testing.T, limited int, retryAfter string) (*httptest.Server, func() []time.Time) {
	t.Helper()
	var mu sync.Mutex
	var arrivals []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		arrivals = append(arrivals, time.Now())
		count := len(arrivals)
		mu.Unlock()
		if count <= limited {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"Rate limited"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	t.Cleanup(server.Close)
	return server, func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Time(nil), arrivals...)
	}
}

var getTest = Request{Method: http.MethodGet, Endpoint: "/test"}

func TestClient_RetryWaitsForRetryAfter(t *testing.T) {
	calls := map[string]func(*Client) error{
		"DoRaw": func(client *Client) error {
			_, err := client.DoRaw(context.Background(), getTest)
			return err
		},
		"DoPassthrough": func(client *Client) error {
			resp, err := client.DoPassthrough(context.Background(), getTest)
			if err == nil {
				_ = resp.Body.Close()
			}
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			// Backoff alone would retry after 10ms; the upstream asks for 200ms.
			server, arrivals := rateLimitedServer(t, 1, "0.2")
			require.NoError(t, call(retryWaitTestClient(server.URL)))

			got := arrivals()
			require.Len(t, got, 2)
			assert.GreaterOrEqual(t, got[1].Sub(got[0]), 200*time.Millisecond)
		})
	}
}

// A Retry-After beyond max_backoff is not worth waiting for: the 429 reaches
// the caller at once, with its Retry-After, after a single upstream attempt.
func TestClient_RetryAfterBeyondMaxBackoffReturnsUpstreamAnswer(t *testing.T) {
	t.Run("DoRaw", func(t *testing.T) {
		server, arrivals := rateLimitedServer(t, 3, "60")
		_, err := retryWaitTestClient(server.URL).DoRaw(context.Background(), getTest)

		var gatewayErr *core.GatewayError
		require.ErrorAs(t, err, &gatewayErr)
		assert.Equal(t, http.StatusTooManyRequests, gatewayErr.HTTPStatusCode())
		assert.Equal(t, "60", gatewayErr.ResponseHeaders.Get("Retry-After"))
		assert.Len(t, arrivals(), 1)
	})
	t.Run("DoPassthrough", func(t *testing.T) {
		server, arrivals := rateLimitedServer(t, 3, "60")
		resp, err := retryWaitTestClient(server.URL).DoPassthrough(context.Background(), getTest)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()

		assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
		assert.Equal(t, "60", resp.Header.Get("Retry-After"))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{"error":{"message":"Rate limited"}}`, string(body))
		assert.Len(t, arrivals(), 1)
	})
}

// A wait the caller's deadline cannot cover returns the upstream 429 instead
// of sleeping into a context deadline error.
func TestClient_RetryAfterBeyondDeadlineReturnsUpstreamAnswer(t *testing.T) {
	server, arrivals := rateLimitedServer(t, 3, "0.5")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := retryWaitTestClient(server.URL).DoRaw(ctx, getTest)

	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded, "want the upstream 429")
	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusTooManyRequests, gatewayErr.HTTPStatusCode())
	assert.Len(t, arrivals(), 1)
}
