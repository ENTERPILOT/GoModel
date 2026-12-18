package providers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

// The fake upstream is a plain httptest server: providertest imports this
// package, so tests inside it cannot import providertest.
func TestForwardPassthrough(t *testing.T) {
	var gotMethod, gotPath, gotBody, gotHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotMethod, gotPath, gotBody, gotHeader = r.Method, r.URL.RequestURI(), string(body), r.Header.Get("X-Client")
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, `{"error":"teapot"}`)
	}))
	t.Cleanup(server.Close)

	var seen llmclient.RequestInfo
	client := llmclient.NewWithHTTPClient(server.Client(), llmclient.Config{
		ProviderName: "test",
		BaseURL:      server.URL,
		Hooks: llmclient.Hooks{OnRequestStart: func(ctx context.Context, info llmclient.RequestInfo) context.Context {
			seen = info
			return ctx
		}},
	}, nil)

	resp, err := ForwardPassthrough(context.Background(), client, "/native/path?x=1", &core.PassthroughRequest{
		Method:    http.MethodPut,
		Endpoint:  "ignored: the caller resolves the endpoint",
		Operation: "chat",
		Model:     "some-model",
		Stream:    true,
		Body:      io.NopCloser(strings.NewReader(`{"a":1}`)),
		Headers:   http.Header{"X-Client": []string{"value"}},
	})
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.MethodPut, gotMethod)
	assert.Equal(t, "/native/path?x=1", gotPath)
	assert.JSONEq(t, `{"a":1}`, gotBody)
	assert.Equal(t, "value", gotHeader)
	assert.Equal(t, "chat", seen.Operation)
	assert.Equal(t, "some-model", seen.Model)
	assert.True(t, seen.Stream)

	// A non-2xx upstream answer is relayed, not turned into an error.
	assert.Equal(t, http.StatusTeapot, resp.StatusCode)
	assert.Equal(t, []string{"yes"}, resp.Headers["X-Upstream"])
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"error":"teapot"}`, string(body))
}

func TestForwardPassthrough_ReturnsTransportErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close()

	client := llmclient.NewWithHTTPClient(server.Client(), llmclient.Config{ProviderName: "test", BaseURL: server.URL}, nil)
	resp, err := ForwardPassthrough(context.Background(), client, "/health", &core.PassthroughRequest{Method: http.MethodGet})
	require.Error(t, err)
	assert.Nil(t, resp)
}
