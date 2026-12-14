package llmclient

import (
	"context"
	"math"
	"net/http"
	"testing"
	"time"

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
		{name: "reset header in bare seconds", status: http.StatusTooManyRequests, headers: http.Header{"X-Ratelimit-Reset-Requests": {"42"}}, want: 42 * time.Second},
		{name: "huge retry-after saturates instead of overflowing", status: http.StatusTooManyRequests, headers: http.Header{"Retry-After": {"1e30"}}, want: math.MaxInt64},
		{name: "infinite retry-after saturates", status: http.StatusTooManyRequests, headers: http.Header{"Retry-After": {"Inf"}}, want: math.MaxInt64},
		{name: "NaN retry-after is ignored", status: http.StatusTooManyRequests, headers: http.Header{"Retry-After": {"NaN"}}, want: 0},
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
