package llmclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// attachResponseHeaders records the upstream response headers on a provider
// GatewayError so failed attempts can be recorded in the request log. It is a no-op for other
// error types or a nil header set.
func attachResponseHeaders(err error, header http.Header) error {
	if header == nil {
		return err
	}
	var gatewayErr *core.GatewayError
	if errors.As(err, &gatewayErr) && gatewayErr != nil {
		gatewayErr.ResponseHeaders = header.Clone()
	}
	return err
}

// Do executes a request with retries and circuit breaking, then unmarshals the response
func (c *Client) Do(ctx context.Context, req Request, result any) error {
	resp, err := c.DoRaw(ctx, req)
	if err != nil {
		return err
	}

	if result != nil {
		if err := json.Unmarshal(resp.Body, result); err != nil {
			return core.NewProviderError(c.config.ProviderName, http.StatusBadGateway, "failed to unmarshal response: "+err.Error(), err)
		}
	}

	return nil
}

// DoRaw executes a request with retries and circuit breaking, returning the raw response.
//
// # Metrics Behavior
//
// Metrics hooks (OnRequestStart/OnRequestEnd) are called at this level to track logical
// requests from the caller's perspective, not individual retry attempts. This ensures:
//
//   - Request counts reflect user-facing requests, not internal HTTP calls
//   - Duration metrics include total time across all retries (useful for SLOs)
//   - In-flight gauge accurately reflects concurrent logical requests
//
// Behavior comparison (hooks at DoRaw vs per-attempt):
//
//	| Scenario                             | Per-attempt (old)           | DoRaw level (current)            |
//	|--------------------------------------|-----------------------------|----------------------------------|
//	| 1 request, succeeds first try        | 1 observation               | 1 observation                    |
//	| 1 request, fails twice then succeeds | 3 observations              | 1 observation (success)          |
//	| 1 request, fails all 3 retries       | 3 observations              | 1 observation (error)            |
//	| Duration metric                      | Each attempt's duration     | Total duration including retries |
//	| In-flight gauge                      | Bounces up/down per attempt | Accurate concurrent count        |
//
// The final status code and error in metrics reflect the outcome after all retry attempts.
func (c *Client) DoRaw(ctx context.Context, req Request) (*Response, error) {
	scope, err := c.beginRequest(ctx, req, false)
	if err != nil {
		closeRawBodyReader(req)
		return nil, err
	}
	ctx = scope.ctx

	var lastErr error
	var lastStatusCode int
	lastErrFromTransport := false
	rules := c.retryRulesForContext(ctx)
	budgets := newRetryBudgets(rules, c.maxAttempts())
	maxAttempts := budgets.maxAttempts
	if req.RawBodyReader != nil {
		maxAttempts = 1
	}
	var nextWait time.Duration

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := c.waitForRetryAttempt(ctx, scope, nextWait); err != nil {
			closeRawBodyReader(req)
			return nil, err
		}
		nextWait = 0

		var attemptStarted time.Time
		resp, err := c.doRequest(ctx, req, func() {
			attemptStarted = c.fireAttemptStart(scope)
		})
		if err != nil {
			lastErr = err
			lastStatusCode = extractStatusCode(err)
			// Caller-side build errors (validation, body conflicts, marshal
			// failures) will repeat deterministically and never reached the
			// upstream — short-circuit without retrying and skip the breaker
			// entirely (a 400 with cbErr=nil would otherwise be recorded as
			// a success by recordCircuitBreakerCompletion).
			if isLocalRequestBuildError(err) {
				if !attemptStarted.IsZero() {
					c.fireAttemptEnd(scope, attemptStarted, lastStatusCode, 0, false, err)
				}
				c.finishRequestWithoutBreaker(scope, lastStatusCode, err)
				return nil, err
			}
			if !attemptStarted.IsZero() {
				c.fireAttemptEnd(scope, attemptStarted, lastStatusCode, 0, false, err)
			}
			lastErrFromTransport = true
			// Client-side timeouts are already the caller's latency budget. Do
			// not retry them, or the logical request can outlive HTTP_TIMEOUT.
			if scope.halfOpenProbe || isClientTimeoutGatewayError(lastErr) {
				c.completeScope(scope, lastStatusCode, lastErr, lastErr)
				return nil, lastErr
			}
			if budgets.allowGateway() {
				wait, retry := c.nextRetryWithBase(ctx, scope, attempt, maxAttempts, 0, 0)
				if retry {
					nextWait = wait
					continue
				}
			}
			break
		}

		// Check for retryable status codes. A configured rule decides both
		// whether this status retries and how many times: max_retries 0
		// disables retries even when the gateway policy would retry it.
		rule, hasRule := ruleForStatus(rules, resp.StatusCode)
		retryable := c.isRetryable(resp.StatusCode)
		if hasRule {
			retryable = rule.MaxRetries > 0
		}
		if retryable {
			lastErr = attachResponseHeaders(core.ParseProviderError(c.config.ProviderName, resp.StatusCode, resp.Body, nil), resp.Header)
			lastStatusCode = resp.StatusCode
			lastErrFromTransport = false
			c.fireAttemptEnd(scope, attemptStarted, lastStatusCode, 0, false, lastErr)
			if scope.halfOpenProbe {
				c.completeScope(scope, lastStatusCode, lastErr, nil)
				return nil, lastErr
			}
			baseDelay, budgeted := budgets.allowStatus(rule, hasRule)
			if budgeted {
				wait, retry := c.nextRetryWithBase(ctx, scope, attempt, maxAttempts, retryWaitHint(resp.StatusCode, resp.Header), baseDelay)
				if retry {
					nextWait = wait
					continue
				}
			}
			break
		}

		// Non-retryable error
		if resp.StatusCode != http.StatusOK {
			parsedErr := attachResponseHeaders(core.ParseProviderError(c.config.ProviderName, resp.StatusCode, resp.Body, nil), resp.Header)
			c.fireAttemptEnd(scope, attemptStarted, resp.StatusCode, 0, false, parsedErr)
			c.completeScope(scope, resp.StatusCode, parsedErr, nil)
			return nil, parsedErr
		}

		// Some providers answer 200 with a bare {"error": ...} body; map it
		// here so the status drives retries, the breaker, and metrics.
		if embedded := core.ParseEmbeddedProviderError(c.config.ProviderName, resp.Body); embedded != nil {
			lastErr = attachResponseHeaders(embedded, resp.Header)
			lastStatusCode = embedded.StatusCode
			lastErrFromTransport = false
			c.fireAttemptEnd(scope, attemptStarted, lastStatusCode, 0, false, lastErr)
			embeddedRule, hasEmbeddedRule := ruleForStatus(rules, embedded.StatusCode)
			embeddedRetryable := c.isRetryable(embedded.StatusCode)
			if hasEmbeddedRule {
				embeddedRetryable = embeddedRule.MaxRetries > 0
			}
			if embeddedRetryable {
				baseDelay, budgeted := budgets.allowStatus(embeddedRule, hasEmbeddedRule)
				if budgeted {
					if wait, retry := c.nextRetryWithBase(ctx, scope, attempt, maxAttempts, retryWaitHint(embedded.StatusCode, resp.Header), baseDelay); retry {
						nextWait = wait
						continue
					}
				}
			}
			c.completeScope(scope, lastStatusCode, lastErr, nil)
			return nil, lastErr
		}

		// Success
		c.fireAttemptEnd(scope, attemptStarted, resp.StatusCode, parseRetryAfterHeaders(resp.Header), false, nil)
		c.completeScope(scope, resp.StatusCode, nil, nil)
		return resp, nil
	}

	// All retries exhausted
	if lastErr != nil {
		var circuitErr error
		if lastErrFromTransport {
			circuitErr = lastErr
		}
		c.completeScope(scope, lastStatusCode, lastErr, circuitErr)
		return nil, lastErr
	}
	return nil, c.failAfterRetries(scope)
}

// DoStream executes a streaming request, returning a ReadCloser
// Note: Streaming requests do NOT retry (as partial data may have been sent)
// Metrics note: Duration is measured from start to stream establishment, not stream close
func (c *Client) DoStream(ctx context.Context, req Request) (io.ReadCloser, error) {
	resp, err := c.DoStreamResponse(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp.Stream, nil
}

// DoStreamResponse is DoStream with the upstream response metadata alongside the
// body. A relay that forwards the bytes verbatim rather than re-encoding them
// (audio) needs the upstream Content-Type to describe what it hands on.
func (c *Client) DoStreamResponse(ctx context.Context, req Request) (*Response, error) {
	scope, err := c.beginRequest(ctx, req, true)
	if err != nil {
		closeRawBodyReader(req)
		return nil, err
	}

	var attemptStarted time.Time
	resp, err := c.doHTTPRequest(scope.ctx, req, func() {
		attemptStarted = c.fireAttemptStart(scope)
	})
	if err != nil {
		statusCode := extractStatusCode(err)
		if !attemptStarted.IsZero() {
			c.fireAttemptEnd(scope, attemptStarted, statusCode, 0, true, err)
		}
		// Caller-side build errors never reached the upstream — skip the
		// breaker entirely so neither RecordFailure nor RecordSuccess fires.
		if isLocalRequestBuildError(err) {
			c.finishRequestWithoutBreaker(scope, statusCode, err)
			return nil, err
		}
		c.completeScope(scope, statusCode, err, err)
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		if readErr != nil {
			respBody = []byte("failed to read error response")
		}
		_ = resp.Body.Close()

		providerErr := attachResponseHeaders(core.ParseProviderError(c.config.ProviderName, resp.StatusCode, respBody, nil), resp.Header)
		c.fireAttemptEnd(scope, attemptStarted, resp.StatusCode, 0, true, providerErr)
		c.completeScope(scope, resp.StatusCode, providerErr, nil)
		return nil, providerErr
	}

	// A 200 stream answered with a buffered {"error": ...} object failed
	// despite its status. Detect it before the scope completes so the breaker
	// and metrics record the failure; later layers cannot revise the outcome.
	// Errors arriving mid-stream inside genuine SSE remain the caller's.
	if embedded := interceptEmbeddedStreamError(c.config.ProviderName, resp); embedded != nil {
		providerErr := attachResponseHeaders(embedded, resp.Header)
		c.fireAttemptEnd(scope, attemptStarted, embedded.StatusCode, 0, true, providerErr)
		c.completeScope(scope, embedded.StatusCode, providerErr, nil)
		return nil, providerErr
	}
	// An empty stream, or one whose first SSE event is an error, fails here
	// for the same reason: before headers are committed, so it can fail over.
	if startErr := interceptStreamStart(c.config.ProviderName, resp); startErr != nil {
		providerErr := attachResponseHeaders(startErr, resp.Header)
		c.fireAttemptEnd(scope, attemptStarted, startErr.StatusCode, 0, true, providerErr)
		c.completeScope(scope, startErr.StatusCode, providerErr, nil)
		return nil, providerErr
	}

	// The stream can outlive the request by minutes while transport internals
	// keep resp.Request reachable. GetBody closes over the fully marshaled
	// request payload; redirects and transparent transport retries only
	// consult it inside Do, so dropping it here releases the payload for the
	// stream's lifetime without changing behavior.
	if resp.Request != nil {
		resp.Request.GetBody = nil
	}

	resp.Body = c.withStreamIdleTimeout(resp.Body)
	c.fireAttemptEnd(scope, attemptStarted, resp.StatusCode, parseRetryAfterHeaders(resp.Header), true, nil)
	c.completeScope(scope, resp.StatusCode, nil, nil)
	c.observeFirstChunk(scope, resp, true)
	return &Response{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Header:      resp.Header,
		Stream:      resp.Body,
	}, nil
}

func canRetryPassthrough(req Request) bool {
	if req.RawBodyReader != nil {
		return false
	}
	if hasIdempotencyKey(req.Headers) {
		return true
	}
	switch strings.ToUpper(strings.TrimSpace(req.Method)) {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut:
		return true
	default:
		return false
	}
}

func hasIdempotencyKey(headers http.Header) bool {
	for key, values := range headers {
		if http.CanonicalHeaderKey(strings.TrimSpace(key)) != "Idempotency-Key" {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				return true
			}
		}
	}
	return false
}

// DoPassthrough executes a request and returns the raw upstream HTTP response.
// Unlike DoRaw, it preserves non-200 responses for the caller to proxy unchanged.
func (c *Client) DoPassthrough(ctx context.Context, req Request) (*http.Response, error) {
	stream := req.Stream || strings.Contains(strings.ToLower(strings.Join(req.Headers.Values("Accept"), ",")), "text/event-stream")
	scope, err := c.beginRequest(ctx, req, stream)
	if err != nil {
		closeRawBodyReader(req)
		return nil, err
	}
	ctx = scope.ctx

	replayable := canRetryPassthrough(req)
	rules := c.retryRulesForContext(ctx)
	budgets := newRetryBudgets(rules, c.maxAttempts())
	maxAttempts := 1
	if replayable {
		maxAttempts = budgets.maxAttempts
	}
	var nextWait time.Duration

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := c.waitForRetryAttempt(ctx, scope, nextWait); err != nil {
			closeRawBodyReader(req)
			return nil, err
		}
		nextWait = 0

		var attemptStarted time.Time
		resp, err := c.doHTTPRequest(ctx, req, func() {
			attemptStarted = c.fireAttemptStart(scope)
		})
		if err != nil {
			statusCode := extractStatusCode(err)
			if !attemptStarted.IsZero() {
				c.fireAttemptEnd(scope, attemptStarted, statusCode, 0, stream, err)
			}
			// Caller-side build errors will repeat and never hit the upstream;
			// skip the breaker entirely (cbErr=nil would otherwise record a
			// spurious success for a 400-class status).
			if isLocalRequestBuildError(err) {
				c.finishRequestWithoutBreaker(scope, statusCode, err)
				return nil, err
			}
			if isClientTimeoutGatewayError(err) {
				c.completeScope(scope, statusCode, err, err)
				return nil, err
			}
			if budgets.allowGateway() {
				wait, retry := c.nextRetryWithBase(ctx, scope, attempt, maxAttempts, 0, 0)
				if retry {
					nextWait = wait
					continue
				}
			}
			c.completeScope(scope, statusCode, err, err)
			return nil, err
		}

		retryAfter := parseRetryAfterHeaders(resp.Header)
		rule, hasRule := ruleForStatus(rules, resp.StatusCode)
		retryable := c.isRetryable(resp.StatusCode)
		if hasRule {
			retryable = rule.MaxRetries > 0
		}
		if retryable {
			c.fireAttemptEnd(scope, attemptStarted, resp.StatusCode, retryAfter, stream, nil)
			// A response that will not be retried is proxied as it is, so the
			// caller sees the upstream status, body and Retry-After.
			baseDelay, budgeted := budgets.allowStatus(rule, hasRule)
			retry := false
			var wait time.Duration
			if budgeted {
				wait, retry = c.nextRetryWithBase(ctx, scope, attempt, maxAttempts, retryWaitHint(resp.StatusCode, resp.Header), baseDelay)
			}
			if !retry {
				scope.retryAfter = retryAfter
				c.completeScope(scope, resp.StatusCode, nil, nil)
				return resp, nil
			}
			_ = resp.Body.Close()
			nextWait = wait
			continue
		}

		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			// The response settles what a bounded body peek could not: an
			// uncertain request that came back as JSON completes here as a
			// buffered call, so hooks see the resolved stream state.
			responseStream := stream || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
			scope.requestInfo.Stream = responseStream
			scope.requestInfo.StreamUncertain = false
			c.fireAttemptEnd(scope, attemptStarted, resp.StatusCode, retryAfter, responseStream, nil)
			c.completeScope(scope, resp.StatusCode, nil, nil)
			c.observeFirstChunk(scope, resp, responseStream)
			return resp, nil
		}
		scope.retryAfter = retryAfter
		c.fireAttemptEnd(scope, attemptStarted, resp.StatusCode, retryAfter, stream, nil)
		c.completeScope(scope, resp.StatusCode, nil, nil)
		return resp, nil
	}

	return nil, c.failAfterRetries(scope)
}
