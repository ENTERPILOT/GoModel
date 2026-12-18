package llmclient

import (
	"context"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// rateLimitWindow names the OpenAI-style headers describing one quota window.
type rateLimitWindow struct {
	remaining string
	reset     string
}

var rateLimitWindows = []rateLimitWindow{
	{remaining: "X-Ratelimit-Remaining-Requests", reset: "X-Ratelimit-Reset-Requests"},
	{remaining: "X-Ratelimit-Remaining-Tokens", reset: "X-Ratelimit-Reset-Tokens"},
}

// nextRetry reports whether a request whose attempt failed gets another one,
// and how long to wait before it. hint is the wait the failed response asked
// for (see retryWaitHint), or 0.
func (c *Client) nextRetry(ctx context.Context, scope requestScope, attempt, maxAttempts int, hint time.Duration) (time.Duration, bool) {
	return c.nextRetryWithBase(ctx, scope, attempt, maxAttempts, hint, 0)
}

func (c *Client) nextRetryWithBase(ctx context.Context, scope requestScope, attempt, maxAttempts int, hint, baseDelay time.Duration) (time.Duration, bool) {
	if scope.halfOpenProbe || attempt >= maxAttempts-1 {
		return 0, false
	}
	return c.retryDelayWithBase(ctx, attempt+1, hint, baseDelay)
}

// retryDelay returns the wait before retry attempt (1-based) and whether to
// make it at all. A retry earlier than the upstream asked for burns an attempt
// on an answer that cannot change, so the wait is never shorter than hint. A
// hint beyond MaxBackoff, or a wait the caller's deadline cannot cover, ends
// the retries: the caller gets the upstream answer, Retry-After included, now
// rather than the same answer or a deadline error later.
func (c *Client) retryDelay(ctx context.Context, attempt int, hint time.Duration) (time.Duration, bool) {
	return c.retryDelayWithBase(ctx, attempt, hint, 0)
}

func (c *Client) retryDelayWithBase(ctx context.Context, attempt int, hint, baseDelay time.Duration) (time.Duration, bool) {
	wait := baseDelay
	if wait <= 0 {
		wait = c.calculateBackoff(attempt)
	}
	if hint > 0 {
		maxBackoff := c.config.Retry.MaxBackoff
		if hint > maxBackoff {
			return 0, false
		}
		// Requests rejected by the same 429 would otherwise all return at
		// the same instant; spread them, but only later than asked.
		wait = max(wait, min(hint+c.retryAfterJitter(hint), maxBackoff))
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
		return 0, false
	}
	return wait, true
}

func (c *Client) retryAfterJitter(hint time.Duration) time.Duration {
	factor := c.config.Retry.JitterFactor
	if factor <= 0 {
		return 0
	}
	//nolint:gosec // math/rand is fine for jitter, no crypto needed
	return time.Duration(float64(hint) * factor * rand.Float64())
}

// retryWaitHint is the wait the upstream asked for before retrying a request
// that failed with statusCode. The x-ratelimit-reset-* headers describe quota
// windows, not the failure, so they count only for a 429: the reset of the
// exhausted window, or the later reset when none reports itself exhausted.
func retryWaitHint(statusCode int, headers http.Header) time.Duration {
	if d := explicitRetryAfter(headers); d > 0 {
		return d
	}
	if statusCode != http.StatusTooManyRequests || len(headers) == 0 {
		return 0
	}
	var exhausted, latest time.Duration
	for _, window := range rateLimitWindows {
		reset := durationHeader(headers, window.reset)
		latest = max(latest, reset)
		if remaining, err := strconv.ParseFloat(strings.TrimSpace(headers.Get(window.remaining)), 64); err == nil && remaining <= 0 {
			exhausted = max(exhausted, reset)
		}
	}
	if exhausted > 0 {
		return exhausted
	}
	return latest
}
