package llmclient_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests live in an external package so they can fake the upstream with
// providertest, which itself imports llmclient.

var getTest = llmclient.Request{Method: http.MethodGet, Endpoint: "/test"}

func retryClient(baseURL string) *llmclient.Client {
	config := llmclient.DefaultConfig("test", baseURL)
	config.Retry.MaxRetries = 2
	config.Retry.InitialBackoff = 10 * time.Millisecond
	config.Retry.BackoffFactor = 2
	config.Retry.MaxBackoff = time.Second
	config.Retry.JitterFactor = 0
	return llmclient.New(config, nil)
}

// rateLimitedServer answers 429 with the given Retry-After until `limited`
// requests have arrived, then 200.
func rateLimitedServer(t *testing.T, limited int, retryAfter string) (string, *providertest.Capture) {
	t.Helper()
	var capture *providertest.Capture
	server, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		if capture.Count() <= limited {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"Rate limited"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	})
	return server.URL, capture
}

func TestClient_RetryWaitsForRetryAfter(t *testing.T) {
	calls := map[string]func(*llmclient.Client) error{
		"DoRaw": func(client *llmclient.Client) error {
			_, err := client.DoRaw(context.Background(), getTest)
			return err
		},
		"DoPassthrough": func(client *llmclient.Client) error {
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
			url, capture := rateLimitedServer(t, 1, "0.2")
			started := time.Now()
			require.NoError(t, call(retryClient(url)))

			assert.GreaterOrEqual(t, time.Since(started), 200*time.Millisecond)
			assert.Equal(t, 2, capture.Count())
		})
	}
}

// A Retry-After beyond max_backoff is not worth waiting for: the 429 reaches
// the caller at once, with its Retry-After, after a single upstream attempt.
func TestClient_RetryAfterBeyondMaxBackoffReturnsUpstreamAnswer(t *testing.T) {
	t.Run("DoRaw", func(t *testing.T) {
		url, capture := rateLimitedServer(t, 3, "60")
		_, err := retryClient(url).DoRaw(context.Background(), getTest)

		var gatewayErr *core.GatewayError
		require.ErrorAs(t, err, &gatewayErr)
		assert.Equal(t, http.StatusTooManyRequests, gatewayErr.HTTPStatusCode())
		assert.Equal(t, "60", gatewayErr.ResponseHeaders.Get("Retry-After"))
		assert.Equal(t, 1, capture.Count())
	})
	t.Run("DoPassthrough", func(t *testing.T) {
		url, capture := rateLimitedServer(t, 3, "60")
		resp, err := retryClient(url).DoPassthrough(context.Background(), getTest)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()

		assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
		assert.Equal(t, "60", resp.Header.Get("Retry-After"))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{"error":{"message":"Rate limited"}}`, string(body))
		assert.Equal(t, 1, capture.Count())
	})
}

// A wait the caller's deadline cannot cover returns the upstream 429 instead
// of sleeping into a context deadline error.
func TestClient_RetryAfterBeyondDeadlineReturnsUpstreamAnswer(t *testing.T) {
	url, capture := rateLimitedServer(t, 3, "0.5")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := retryClient(url).DoRaw(ctx, getTest)

	require.NotErrorIs(t, err, context.DeadlineExceeded, "want the upstream 429")
	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusTooManyRequests, gatewayErr.HTTPStatusCode())
	assert.Equal(t, 1, capture.Count())
}
