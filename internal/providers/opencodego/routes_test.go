package opencodego

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A lookup waiting for another caller's fetch returns as soon as its own
// context ends instead of blocking until the shared fetch finishes.
func TestModelRoutes_LookupHonorsContextWhileFetchInFlight(t *testing.T) {
	routes := &modelRoutes{}
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	releaseFetch := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFetch()
	fetch := func(context.Context) error {
		startedOnce.Do(func() { close(started) })
		<-release
		return nil
	}
	leader := make(chan []string, 1)
	go func() { leader <- routes.lookup(context.Background(), "new-model", fetch) }()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	got := make(chan []string, 1)
	go func() { got <- routes.lookup(ctx, "new-model", fetch) }()

	select {
	case apis := <-got:
		assert.Nil(t, apis, "an unknown model whose lookup context ended routes to chat completions")
		assert.Less(t, time.Since(start), time.Second,
			"lookup must return when its context ends, not wait for the shared fetch")
	case <-time.After(2 * time.Second):
		t.Fatal("lookup blocked on another caller's fetch")
	}

	releaseFetch()
	assert.Nil(t, <-leader)
}

// doneCountingContext records when a lookup reaches its wait over the shared
// fetch (lookup calls ctx.Done() only in that select), so the test can wait for
// every caller before releasing the fetch.
type doneCountingContext struct {
	context.Context
	done      chan struct{}
	doneCalls atomic.Int32
}

func (c *doneCountingContext) Done() <-chan struct{} {
	c.doneCalls.Add(1)
	return c.done
}

// Concurrent lookups for an unknown model share one listing fetch instead of
// each starting their own. Every caller must be blocked on the shared fetch
// before it is released; otherwise a follower arriving after the release would
// read the populated cache and a single-flight bug would go unnoticed.
func TestModelRoutes_ConcurrentLookupsShareOneFetch(t *testing.T) {
	routes := &modelRoutes{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFetch := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFetch()
	var fetches atomic.Int32
	fetch := func(context.Context) error {
		if fetches.Add(1) == 1 {
			started <- struct{}{}
		}
		<-release
		routes.set(map[string][]string{"new-model": {"responses"}})
		return nil
	}
	const callers = 8
	ctx := &doneCountingContext{Context: context.Background(), done: make(chan struct{})}
	results := make(chan []string, callers)
	for range callers {
		go func() {
			results <- routes.lookup(ctx, "new-model", fetch)
		}()
	}
	<-started
	require.Eventually(t, func() bool { return ctx.doneCalls.Load() >= callers },
		2*time.Second, time.Millisecond,
		"every caller must be blocked on the shared fetch before it is released")
	releaseFetch()
	for range callers {
		assert.Equal(t, []string{"responses"}, <-results)
	}
	assert.Equal(t, int32(1), fetches.Load(), "concurrent lookups must share one fetch")
}

// A failed GET /models is a control-plane failure: it says nothing about
// inference, so it must not open the provider-level circuit breaker. With the
// listing on the breaker and a threshold of 1, one failed listing made the
// /chat/completions fallback answer 503 even though inference still worked.
func TestFetchModelAPIs_ListingFailureKeepsCircuitClosed(t *testing.T) {
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/models": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		},
		"/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, providertest.ChatCompletionJSON)
		},
	})
	opts := providertest.Options(llmclient.Hooks{})
	opts.HTTPClient = server.Client()
	opts.Resilience.Retry.MaxRetries = 0
	opts.Resilience.CircuitBreaker.FailureThreshold = 1
	p := New(providers.ProviderConfig{APIKey: "sk-opencode", BaseURL: server.URL}, opts).(*Provider)

	require.Error(t, p.fetchModelAPIs(t.Context()), "the listing itself must still report its failure")

	_, err := p.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:    "glm-5.1",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err, "a failed listing must not fail inference on an open circuit")
	assert.Equal(t, "/chat/completions", capture.Last(t).Path)
}
