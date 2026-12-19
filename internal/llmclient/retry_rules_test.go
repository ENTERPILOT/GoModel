package llmclient_test

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

func retryRulesTestClient(t *testing.T, statusQueue []int) (*llmclient.Client, *providertest.Capture) {
	t.Helper()
	return retryRulesTestClientWithMaxRetries(t, statusQueue, 5)
}

func retryRulesTestClientWithMaxRetries(t *testing.T, statusQueue []int, maxRetries int) (*llmclient.Client, *providertest.Capture) {
	t.Helper()
	var capture *providertest.Capture
	server, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		i := capture.Count() - 1
		if i < len(statusQueue) {
			w.WriteHeader(statusQueue[i])
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	cfg := llmclient.DefaultConfig("test", server.URL)
	cfg.Retry.MaxRetries = maxRetries
	cfg.Retry.InitialBackoff = time.Millisecond
	cfg.Retry.MaxBackoff = time.Millisecond
	cfg.Retry.BackoffFactor = 1
	cfg.Retry.JitterFactor = 0
	cfg.CircuitBreaker.Enabled = false
	return llmclient.New(cfg, nil), capture
}

func retryRulesRequest() llmclient.Request {
	return llmclient.Request{Method: http.MethodPost, Endpoint: "/chat/completions", Body: map[string]any{}}
}

func TestClient_PerStatusRetryRuleOverridesMaxRetries(t *testing.T) {
	client, capture := retryRulesTestClient(t, []int{503, 503})

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 503, MaxRetries: 1, Delay: time.Millisecond},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.Error(t, err)
	assert.Equal(t, 2, capture.Count(), "a 503 rule with one retry makes exactly two attempts")
}

func TestClient_PerStatusRetryRuleCanIncreaseBudget(t *testing.T) {
	client, capture := retryRulesTestClientWithMaxRetries(t, []int{503, 503, 503, 503}, 1)

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 503, MaxRetries: 3, Delay: time.Millisecond},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.Error(t, err)
	assert.Equal(t, 4, capture.Count(), "a 503 rule with three retries expands a one-retry gateway budget to four attempts")
}

func TestClient_PerStatusRetryRuleCanDisableRetry(t *testing.T) {
	client, capture := retryRulesTestClient(t, []int{429, 429, 429})

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 0},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.Error(t, err)
	assert.Equal(t, 1, capture.Count(), "a rule with zero retries disables retries for its status")
}

func TestClient_PerStatusRetryRuleUsesItsOwnDelay(t *testing.T) {
	client, capture := retryRulesTestClient(t, []int{429, 200})

	const delay = 60 * time.Millisecond
	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 2, Delay: delay},
	})
	started := time.Now()
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.NoError(t, err)
	assert.Equal(t, 2, capture.Count())
	assert.GreaterOrEqual(t, time.Since(started), delay, "the retry waits the rule's fixed delay")
}

func TestClient_StatusWithoutRuleKeepsConfiguredRetry(t *testing.T) {
	client, capture := retryRulesTestClient(t, []int{502, 200})

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 0},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.NoError(t, err)
	assert.Equal(t, 2, capture.Count(), "a status with no rule keeps the configured retry policy")
}

func TestClient_RetryRulesFromModelResolution(t *testing.T) {
	client, capture := retryRulesTestClient(t, []int{500, 200})

	ctx := core.WithWorkflow(context.Background(), &core.Workflow{
		Resolution: &core.RequestModelResolution{
			RetryRules: core.UpstreamRetryRules{{Status: 500, MaxRetries: 1, Delay: time.Millisecond}},
		},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.NoError(t, err)
	assert.Equal(t, 2, capture.Count(), "rules on the request resolution drive retries")
}

func TestClient_StatusWithoutRuleKeepsGatewayBudgetWhenAnotherRuleExpandsLoop(t *testing.T) {
	client, capture := retryRulesTestClientWithMaxRetries(t, []int{502, 502, 502, 502}, 1)

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 5, Delay: time.Millisecond},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.Error(t, err)
	assert.Equal(t, 2, capture.Count(), "an unrelated high-budget rule must not extend retries for 502")
}

func TestClient_StatusRetryBudgetsAreIndependent(t *testing.T) {
	client, capture := retryRulesTestClientWithMaxRetries(t, []int{429, 503, 200}, 0)

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 2, Delay: time.Millisecond},
		{Status: 503, MaxRetries: 1, Delay: time.Millisecond},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.NoError(t, err)
	assert.Equal(t, 3, capture.Count(), "a 429 retry must not consume the separate 503 retry budget")
}

func TestClient_EmbeddedErrorWithoutRuleKeepsGatewayBudgetWhenAnotherRuleExpandsLoop(t *testing.T) {
	server, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":{"message":"upstream down","code":503}}`)
	})
	cfg := llmclient.DefaultConfig("test", server.URL)
	cfg.Retry.MaxRetries = 1
	cfg.Retry.InitialBackoff = time.Millisecond
	cfg.Retry.MaxBackoff = time.Millisecond
	cfg.Retry.BackoffFactor = 1
	cfg.Retry.JitterFactor = 0
	cfg.CircuitBreaker.Enabled = false
	client := llmclient.New(cfg, nil)

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 5, Delay: time.Millisecond},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.Error(t, err)
	assert.Equal(t, 2, capture.Count(), "an unrelated high-budget rule must not extend retries for an embedded 503")
}

func TestClient_TransportFailureKeepsGatewayBudgetWhenAnotherRuleExpandsLoop(t *testing.T) {
	server, _ := providertest.Server(t, func(http.ResponseWriter, *http.Request) {})
	baseURL := server.URL
	server.Close()

	cfg := llmclient.DefaultConfig("test", baseURL)
	cfg.Retry.MaxRetries = 1
	cfg.Retry.InitialBackoff = time.Millisecond
	cfg.Retry.MaxBackoff = time.Millisecond
	cfg.Retry.BackoffFactor = 1
	cfg.Retry.JitterFactor = 0
	cfg.CircuitBreaker.Enabled = false
	var attempts atomic.Int32
	cfg.Hooks.OnAttemptStart = func(context.Context, llmclient.RequestInfo) {
		attempts.Add(1)
	}
	client := llmclient.New(cfg, nil)

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 5, Delay: time.Millisecond},
	})
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.Error(t, err)
	assert.Equal(t, int32(2), attempts.Load(), "an unrelated high-budget rule must not extend transport-failure retries")
}

func TestClient_EmptyAttemptRetryRulesOverrideResolutionRules(t *testing.T) {
	client, capture := retryRulesTestClient(t, []int{500, 200})

	ctx := core.WithWorkflow(context.Background(), &core.Workflow{
		Resolution: &core.RequestModelResolution{
			RetryRules: core.UpstreamRetryRules{{Status: 500, MaxRetries: 1, Delay: time.Millisecond}},
		},
	})
	ctx = httpclient.WithAttemptRetryRules(ctx, nil)
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.Error(t, err)
	assert.Equal(t, 1, capture.Count(), "an explicit empty override selects the gateway policy, not inherited model rules")
}

func TestClient_NonReplayablePassthroughReturnsUpstreamResponse(t *testing.T) {
	client, capture := retryRulesTestClient(t, []int{429, 429})

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 2, Delay: time.Millisecond},
	})
	resp, err := client.DoPassthrough(ctx, llmclient.Request{
		Method:   http.MethodPost,
		Endpoint: "/test",
		RawBody:  []byte(`{"hello":"world"}`),
		Headers:  http.Header{"Content-Type": {"application/json"}},
	})
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Empty(t, body)
	assert.Equal(t, 1, capture.Count(), "a body that cannot be replayed makes one attempt even when its status has a rule")
}

func TestClient_RetryRuleDelayStillHonorsRetryAfter(t *testing.T) {
	var capture *providertest.Capture
	server, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		if capture.Count() == 1 {
			w.Header().Set("Retry-After", "0.06")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	cfg := llmclient.DefaultConfig("test", server.URL)
	cfg.Retry.MaxRetries = 0
	cfg.Retry.InitialBackoff = time.Millisecond
	cfg.Retry.MaxBackoff = time.Second
	cfg.Retry.JitterFactor = 0
	cfg.CircuitBreaker.Enabled = false
	client := llmclient.New(cfg, nil)

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 1, Delay: time.Millisecond},
	})
	started := time.Now()
	_, err := client.DoRaw(ctx, retryRulesRequest())
	require.NoError(t, err)
	assert.Equal(t, 2, capture.Count())
	assert.GreaterOrEqual(t, time.Since(started), 60*time.Millisecond, "a short rule delay must not retry before the upstream's Retry-After")
}

func TestClient_DoStreamDocumentsSingleAttemptExclusion(t *testing.T) {
	client, capture := retryRulesTestClient(t, []int{429, 200})

	ctx := httpclient.WithAttemptRetryRules(context.Background(), []httpclient.AttemptRetryRule{
		{Status: 429, MaxRetries: 2, Delay: time.Millisecond},
	})
	_, err := client.DoStream(ctx, llmclient.Request{Method: http.MethodPost, Endpoint: "/chat/completions", Body: map[string]any{}, Stream: true})
	require.Error(t, err)
	assert.Equal(t, 1, capture.Count(), "streaming requests keep the client's existing single-attempt behavior")
}
