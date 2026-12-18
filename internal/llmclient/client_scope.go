package llmclient

import (
	"context"
	"errors"
	"io"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

// ErrCircuitOpen is wrapped by the error returned when an open circuit
// breaker rejects a request before it reaches the provider, so observers can
// tell a fast-fail rejection apart from the upstream failure that tripped it.
var ErrCircuitOpen = errors.New("circuit breaker is open")

type circuitBreakerBypassKey struct{}

// WithoutCircuitBreaker marks ctx so requests made with it neither wait on the
// circuit breaker nor count toward it. Model discovery and availability probes
// use it: a failing control-plane endpoint says nothing about inference, so it
// must not pause inference traffic, and a working one must not close a circuit
// that inference failures opened.
func WithoutCircuitBreaker(ctx context.Context) context.Context {
	return context.WithValue(ctx, circuitBreakerBypassKey{}, true)
}

type requestScope struct {
	ctx           context.Context
	startedAt     time.Time
	requestInfo   RequestInfo
	breaker       *circuitBreaker
	halfOpenProbe bool
	retryAfter    time.Duration
}

func (c *Client) beginRequest(ctx context.Context, req Request, stream bool) (requestScope, error) {
	if c.configErr != nil {
		return requestScope{}, core.NewInvalidRequestError("invalid resilience configuration: "+c.configErr.Error(), c.configErr)
	}
	scope := requestScope{
		ctx:       ctx,
		startedAt: time.Now(),
		requestInfo: RequestInfo{
			Provider:        c.config.ProviderName,
			Model:           requestModel(req),
			Operation:       req.Operation,
			Endpoint:        req.Endpoint,
			Method:          req.Method,
			Stream:          stream,
			StreamUncertain: req.StreamUncertain,
		},
	}

	if c.config.Hooks.OnRequestStart != nil {
		scope.ctx = c.config.Hooks.OnRequestStart(scope.ctx, scope.requestInfo)
	}

	if ctx.Value(circuitBreakerBypassKey{}) != nil {
		return scope, nil
	}

	scope.breaker = c.breakerForRequest(ctx, scope.requestInfo.Model)
	if scope.breaker == nil && c.circuitBreaker != nil {
		err := core.NewProviderError(c.config.ProviderName, http.StatusServiceUnavailable,
			"model circuit breaker capacity exhausted for provider "+c.config.ProviderName, nil)
		c.finishRequest(scope, http.StatusServiceUnavailable, err)
		return requestScope{}, err
	}
	if scope.breaker != nil {
		allowed, probe := scope.breaker.acquire()
		if !allowed {
			err := core.NewProviderError(c.config.ProviderName, http.StatusServiceUnavailable,
				"circuit breaker is open - provider "+c.config.ProviderName+" temporarily unavailable", ErrCircuitOpen)
			c.finishRequest(scope, http.StatusServiceUnavailable, err)
			return requestScope{}, err
		}
		scope.halfOpenProbe = probe
	}

	return scope, nil
}

func requestModel(req Request) string {
	if model := strings.TrimSpace(req.Model); model != "" {
		return model
	}
	return extractModel(req.Body)
}

func (c *Client) finishRequest(scope requestScope, statusCode int, err error) {
	c.releaseModelBreaker(scope.requestInfo.Model, scope.breaker)
	if c.config.Hooks.OnRequestEnd == nil {
		return
	}
	// Under provider scope the reported state stays the provider's: a model
	// breaker charged for a per-model timeout (see breakerForRequest) must
	// not show the whole provider's circuit as open.
	breaker := scope.breaker
	if breaker != nil && c.config.CircuitBreaker.Scope != "model" {
		breaker = c.circuitBreaker
	}
	circuitState := ""
	if breaker != nil {
		circuitState = breaker.State()
	}
	modelCircuitState := ""
	if scope.breaker != nil && scope.breaker != c.circuitBreaker {
		modelCircuitState = scope.breaker.State()
	}
	retryAfter := parseRetryAfter(err)
	if retryAfter == 0 {
		retryAfter = scope.retryAfter
	}
	c.config.Hooks.OnRequestEnd(scope.ctx, ResponseInfo{
		Provider:          c.config.ProviderName,
		ProviderType:      scope.requestInfo.ProviderType,
		Model:             scope.requestInfo.Model,
		Operation:         scope.requestInfo.Operation,
		Endpoint:          scope.requestInfo.Endpoint,
		Method:            scope.requestInfo.Method,
		StatusCode:        statusCode,
		Duration:          time.Since(scope.startedAt),
		RetryAfter:        retryAfter,
		Stream:            scope.requestInfo.Stream,
		StreamUncertain:   scope.requestInfo.StreamUncertain,
		Error:             err,
		CircuitState:      circuitState,
		ModelCircuitState: modelCircuitState,
	})
}

func (c *Client) fireAttemptStart(scope requestScope) time.Time {
	started := time.Now()
	if c.config.Hooks.OnAttemptStart != nil {
		info := scope.requestInfo
		info.Provider = c.config.ProviderName
		c.config.Hooks.OnAttemptStart(scope.ctx, info)
	}
	return started
}

func (c *Client) fireAttemptEnd(scope requestScope, attemptStarted time.Time, statusCode int, retryAfter time.Duration, stream bool, err error) {
	if c.config.Hooks.OnAttemptEnd == nil {
		return
	}
	if retryAfter == 0 {
		retryAfter = parseRetryAfter(err)
	}
	c.config.Hooks.OnAttemptEnd(scope.ctx, ResponseInfo{
		Provider:        c.config.ProviderName,
		ProviderType:    scope.requestInfo.ProviderType,
		Model:           scope.requestInfo.Model,
		Operation:       scope.requestInfo.Operation,
		Endpoint:        scope.requestInfo.Endpoint,
		Method:          scope.requestInfo.Method,
		StatusCode:      statusCode,
		Duration:        time.Since(attemptStarted),
		RetryAfter:      retryAfter,
		Stream:          stream,
		StreamUncertain: scope.requestInfo.StreamUncertain,
		Error:           err,
	})
}

func (c *Client) finishStreamFirstChunk(scope requestScope, statusCode int) {
	if c.config.Hooks.OnStreamFirstChunk == nil {
		return
	}
	c.config.Hooks.OnStreamFirstChunk(scope.ctx, ResponseInfo{
		Provider:        c.config.ProviderName,
		ProviderType:    scope.requestInfo.ProviderType,
		Model:           scope.requestInfo.Model,
		Operation:       scope.requestInfo.Operation,
		Endpoint:        scope.requestInfo.Endpoint,
		Method:          scope.requestInfo.Method,
		StatusCode:      statusCode,
		Duration:        time.Since(scope.startedAt),
		Stream:          true,
		StreamUncertain: scope.requestInfo.StreamUncertain,
	})
}

func (c *Client) finishStreamEmpty(scope requestScope, statusCode int, err error) {
	if c.config.Hooks.OnStreamEmpty == nil {
		return
	}
	c.config.Hooks.OnStreamEmpty(scope.ctx, ResponseInfo{
		Provider:     c.config.ProviderName,
		ProviderType: scope.requestInfo.ProviderType,
		Model:        scope.requestInfo.Model,
		Operation:    scope.requestInfo.Operation,
		Endpoint:     scope.requestInfo.Endpoint,
		Method:       scope.requestInfo.Method,
		StatusCode:   statusCode,
		Duration:     time.Since(scope.startedAt),
		Stream:       true,
		Error:        err,
	})
}

func (c *Client) finishStreamClose(scope requestScope, bodyDuration time.Duration, err error) {
	if c.config.Hooks.OnStreamClose == nil {
		return
	}
	var outputTokens int
	if counter := core.StreamOutputTokensFromContext(scope.ctx); counter != nil {
		outputTokens = int(counter.Load())
	}
	c.config.Hooks.OnStreamClose(scope.ctx, StreamCloseInfo{
		Provider:     c.config.ProviderName,
		ProviderType: scope.requestInfo.ProviderType,
		Model:        scope.requestInfo.Model,
		Operation:    scope.requestInfo.Operation,
		Endpoint:     scope.requestInfo.Endpoint,
		BodyDuration: bodyDuration,
		OutputTokens: outputTokens,
		Error:        err,
	})
}

func (c *Client) observeFirstChunk(scope requestScope, resp *http.Response, stream bool) {
	if resp == nil || resp.Body == nil || !stream {
		return
	}
	establishedAt := time.Now()
	resp.Body = &firstChunkReadCloser{
		ReadCloser: resp.Body,
		onFirstChunk: func() {
			c.finishStreamFirstChunk(scope, resp.StatusCode)
		},
		onEmpty: func(err error) {
			c.finishStreamEmpty(scope, resp.StatusCode, err)
		},
		onClose: func(readErr error) {
			c.finishStreamClose(scope, time.Since(establishedAt), readErr)
		},
	}
}

// firstChunkReadCloser reports the first moment a stream body delivers bytes,
// or that it ended before delivering any, plus terminal stream closure.
type firstChunkReadCloser struct {
	io.ReadCloser
	once         sync.Once
	closeOnce    sync.Once
	mu           sync.Mutex
	readErr      error
	onFirstChunk func()
	onEmpty      func(err error)
	onClose      func(readErr error)
}

func (r *firstChunkReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	switch {
	case n > 0:
		r.once.Do(r.onFirstChunk)
	case err != nil:
		r.once.Do(func() { r.onEmpty(err) })
	}
	// Record any non-EOF terminal read error while deferring OnStreamClose to
	// Close() so outer SSE observers finish flushing buffered events (even one
	// lacking a trailing blank-line separator before a mid-stream read error)
	// into the context output-token counter before OnStreamClose reads it.
	if err != nil && !errors.Is(err, io.EOF) {
		r.mu.Lock()
		if r.readErr == nil {
			r.readErr = err
		}
		r.mu.Unlock()
	}
	return n, err
}

func (r *firstChunkReadCloser) Close() error {
	err := r.ReadCloser.Close()
	r.fireClose()
	return err
}

func (r *firstChunkReadCloser) fireClose() {
	r.closeOnce.Do(func() {
		if r.onClose == nil {
			return
		}
		r.mu.Lock()
		terminal := r.readErr
		r.mu.Unlock()
		r.onClose(terminal)
	})
}

// parseRetryAfter extracts an upstream Retry-After (seconds or HTTP-date) or
// rate-limit reset duration from a GatewayError's captured response headers.
func parseRetryAfter(err error) time.Duration {
	if err == nil {
		return 0
	}
	var gatewayErr *core.GatewayError
	if !errors.As(err, &gatewayErr) || gatewayErr == nil {
		return 0
	}
	return parseRetryAfterHeaders(gatewayErr.ResponseHeaders)
}

func parseRetryAfterHeaders(headers http.Header) time.Duration {
	if d := explicitRetryAfter(headers); d > 0 {
		return d
	}
	for _, limit := range rateLimitWindows {
		if d := durationHeader(headers, limit.reset); d > 0 {
			return d
		}
	}
	return 0
}

// explicitRetryAfter reads the wait an upstream names outright:
// retry-after-ms (OpenAI, Azure) or Retry-After in seconds or as an HTTP-date.
func explicitRetryAfter(headers http.Header) time.Duration {
	if len(headers) == 0 {
		return 0
	}
	if raw := strings.TrimSpace(headers.Get("Retry-After-Ms")); raw != "" {
		if ms, parseErr := strconv.ParseFloat(raw, 64); parseErr == nil && ms > 0 {
			return floatDuration(ms, time.Millisecond)
		}
	}
	if raw := strings.TrimSpace(headers.Get("Retry-After")); raw != "" {
		if secs, parseErr := strconv.ParseFloat(raw, 64); parseErr == nil && secs > 0 {
			return floatDuration(secs, time.Second)
		}
		if ts, parseErr := http.ParseTime(raw); parseErr == nil {
			if d := time.Until(ts); d > 0 {
				return d
			}
		}
	}
	return 0
}

// durationHeader reads a reset header as a Go duration ("6m0s", as OpenAI
// sends it) or as bare seconds ("42", as GoModel and others send it).
func durationHeader(headers http.Header, key string) time.Duration {
	raw := strings.TrimSpace(headers.Get(key))
	if raw == "" {
		return 0
	}
	if secs, parseErr := strconv.ParseFloat(raw, 64); parseErr == nil && secs > 0 {
		return floatDuration(secs, time.Second)
	}
	if d, parseErr := time.ParseDuration(raw); parseErr == nil && d > 0 {
		return d
	}
	return 0
}

// floatDuration converts a positive count of unit to a Duration, saturating
// instead of overflowing: an out-of-range float-to-int conversion is
// implementation-defined and can turn a huge Retry-After negative, which
// would read as no hint at all.
func floatDuration(count float64, unit time.Duration) time.Duration {
	d := count * float64(unit)
	if d >= math.MaxInt64 {
		return math.MaxInt64
	}
	return time.Duration(d)
}

// completeScope is the standard terminal step for a request that has passed
// beginRequest. It records the circuit-breaker outcome (using cbErr to decide
// whether the failure was transport-level) and emits the metrics observation.
// Use this whenever a code path returns from one of the public Do* methods.
func (c *Client) completeScope(scope requestScope, statusCode int, err, cbErr error) {
	c.recordCircuitBreakerCompletion(scope, statusCode, cbErr)
	c.finishRequest(scope, statusCode, err)
}

// finishRequestWithoutBreaker finalises a request that never reached the
// upstream (local request-build errors): no breaker outcome is recorded, but
// a consumed half-open probe slot must still be returned or the breaker would
// reject all traffic forever.
func (c *Client) finishRequestWithoutBreaker(scope requestScope, statusCode int, err error) {
	c.releaseHalfOpenProbe(scope)
	c.finishRequest(scope, statusCode, err)
}

// releaseHalfOpenProbe frees the breaker's probe slot when this request held
// it but ended without a success/failure verdict.
func (c *Client) releaseHalfOpenProbe(scope requestScope) {
	if scope.breaker != nil && scope.halfOpenProbe {
		scope.breaker.releaseProbe()
	}
}

// failAfterRetries handles the "exhausted retries with no captured error"
// fallback shared by the retrying entry points (DoRaw, DoPassthrough). The
// returned error is also reported through the scope.
func (c *Client) failAfterRetries(scope requestScope) error {
	err := core.NewProviderError(c.config.ProviderName, http.StatusBadGateway,
		"request failed after retries for provider "+c.config.ProviderName, nil)
	c.completeScope(scope, http.StatusBadGateway, err, err)
	return err
}

// waitForRetryAttempt sleeps for wait (see nextRetry; 0 before the first
// attempt) and finalises the scope if the context cancels mid-wait. The
// caller should return early when this returns a non-nil error.
func (c *Client) waitForRetryAttempt(ctx context.Context, scope requestScope, wait time.Duration) error {
	if err := c.waitForRetry(ctx, wait); err != nil {
		c.finishRequest(scope, 0, err)
		return err
	}
	return nil
}

// retryRulesForContext returns the per-status retry rules in effect: explicit
// context overrides first, then the ones resolved for the request's model.
func (c *Client) retryRulesForContext(ctx context.Context) []httpclient.AttemptRetryRule {
	if httpclient.HasAttemptRetryRules(ctx) {
		return httpclient.AttemptRetryRulesFromContext(ctx)
	}
	workflow := core.GetWorkflow(ctx)
	if workflow == nil || workflow.Resolution == nil || len(workflow.Resolution.RetryRules) == 0 {
		return nil
	}
	resolved := workflow.Resolution.RetryRules
	rules := make([]httpclient.AttemptRetryRule, len(resolved))
	for i, rule := range resolved {
		rules[i] = httpclient.AttemptRetryRule{
			Status:     rule.Status,
			MaxRetries: rule.MaxRetries,
			Delay:      rule.Delay,
		}
	}
	return rules
}

// ruleForStatus returns the retry rule for status, if one was configured.
func ruleForStatus(rules []httpclient.AttemptRetryRule, status int) (httpclient.AttemptRetryRule, bool) {
	for _, rule := range rules {
		if rule.Status == status {
			return rule, true
		}
	}
	return httpclient.AttemptRetryRule{}, false
}

func (c *Client) recordCircuitBreakerCompletion(scope requestScope, statusCode int, err error) {
	if scope.breaker == nil {
		return
	}
	if err != nil {
		// A caller-side cancellation aborts the transport but proves nothing
		// about provider health, so it is neither a success nor a failure.
		// Client deadlines (context.DeadlineExceeded) still count: the
		// provider failed to answer within the latency budget.
		if errors.Is(err, context.Canceled) {
			c.releaseHalfOpenProbe(scope)
			return
		}
		scope.breaker.RecordFailure()
		return
	}
	if c.shouldTripCircuitBreaker(statusCode) || c.isSlowCall(scope) {
		scope.breaker.RecordFailure()
		return
	}
	scope.breaker.RecordSuccess()
}

func (c *Client) shouldTripCircuitBreaker(statusCode int) bool {
	return c.failureStatuses[statusCode]
}

// isSlowCall reports whether the provider took longer than the configured
// slow-call threshold to answer. The clock covers the whole logical request,
// retries included, and for streams stops at the first data event. The answer
// is still returned to the caller; only the breaker treats it as a failure.
func (c *Client) isSlowCall(scope requestScope) bool {
	threshold := c.config.CircuitBreaker.SlowCallThreshold
	return threshold > 0 && time.Since(scope.startedAt) > threshold
}

func (c *Client) maxAttempts() int {
	maxAttempts := c.config.Retry.MaxRetries + 1
	if maxAttempts < 1 {
		return 1
	}
	return maxAttempts
}

func (c *Client) waitForRetry(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	// A stopped timer releases its resources immediately; time.After would
	// keep the timer alive until it fires even after the context is cancelled.
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// calculateBackoff calculates the backoff duration for a given attempt with jitter
func (c *Client) calculateBackoff(attempt int) time.Duration {
	retry := c.config.Retry
	backoff := float64(retry.InitialBackoff) * math.Pow(retry.BackoffFactor, float64(attempt-1))
	if backoff > float64(retry.MaxBackoff) {
		backoff = float64(retry.MaxBackoff)
	}

	if retry.JitterFactor > 0 {
		jitter := backoff * retry.JitterFactor
		//nolint:gosec // math/rand is fine for jitter, no crypto needed
		backoff = backoff - jitter + (rand.Float64() * 2 * jitter)
	}

	return time.Duration(backoff)
}

// isRetryable returns true if the status code indicates a retryable error
func (c *Client) isRetryable(statusCode int) bool {
	return c.retryStatuses[statusCode]
}
