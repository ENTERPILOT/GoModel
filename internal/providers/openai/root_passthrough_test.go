package openai

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

func newTestRootPassthrough(apiKey, baseURL string, httpClient *http.Client) *RootPassthrough {
	opts := providertest.Options(llmclient.Hooks{})
	opts.HTTPClient = httpClient
	setHeaders := func(req *http.Request, key string) {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	compat := NewCompatibleProvider(apiKey, opts, CompatibleProviderConfig{
		ProviderName: "local",
		BaseURL:      baseURL,
		SetHeaders:   setHeaders,
	})
	return NewRootPassthrough(compat, opts, setHeaders, []string{"/models", "/chat/completions"})
}

func passthroughRequest(endpoint string) *core.PassthroughRequest {
	return &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: endpoint,
		Body:     io.NopCloser(strings.NewReader(`{}`)),
		Headers:  http.Header{"Content-Type": []string{"application/json"}},
	}
}

func TestRootPassthrough_RoutesByEndpoint(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		wantPath string
	}{
		{name: "listed endpoint keeps /v1", endpoint: "chat/completions", wantPath: "/v1/chat/completions"},
		{name: "listed endpoint with a subpath keeps /v1", endpoint: "/models/some-model", wantPath: "/v1/models/some-model"},
		{name: "listed endpoint with a query keeps /v1", endpoint: "models?limit=10", wantPath: "/v1/models"},
		{name: "unlisted endpoint uses the server root", endpoint: "tokenize", wantPath: "/tokenize"},
		{name: "explicit /v1 path is addressed as given", endpoint: "/v1/load_lora_adapter", wantPath: "/v1/load_lora_adapter"},
		{name: "empty endpoint is the server root", endpoint: "", wantPath: "/"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{"ok":true}`)

			surface := newTestRootPassthrough("key", server.URL+"/v1", server.Client())
			resp, err := surface.Passthrough(context.Background(), passthroughRequest(tt.endpoint))
			require.NoError(t, err)
			defer resp.Body.Close()

			sent := capture.Last(t)
			assert.Equal(t, tt.wantPath, sent.Path)
			assert.Equal(t, http.MethodPost, sent.Method)
			assert.Equal(t, "Bearer key", sent.Header.Get("Authorization"))
			assert.JSONEq(t, `{}`, string(sent.Body))
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
}

func TestRootPassthrough_RejectsNilRequest(t *testing.T) {
	surface := newTestRootPassthrough("key", "http://localhost:1/v1", nil)

	resp, err := surface.Passthrough(context.Background(), nil)
	require.Error(t, err)
	assert.Nil(t, resp)

	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, core.ErrorTypeInvalidRequest, gatewayErr.Type)
}

func TestRootPassthrough_SetBaseURLMovesBothClients(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{}`)
	surface := newTestRootPassthrough("key", "http://localhost:1/v1", server.Client())

	surface.SetBaseURL(server.URL + "/v1")

	for endpoint, wantPath := range map[string]string{"models": "/v1/models", "health": "/health"} {
		resp, err := surface.Passthrough(context.Background(), passthroughRequest(endpoint))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, wantPath, capture.Last(t).Path)
	}
}

// The root client reads the compatible provider's keyring, so several
// configured keys rotate across root and /v1 requests as one sequence.
func TestRootPassthrough_SharesKeyRotationWithCompatibleProvider(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{}`)

	opts := providertest.Options(llmclient.Hooks{})
	opts.HTTPClient = server.Client()
	opts.Keys = providers.NewKeyring("key-a", "key-b")
	setHeaders := func(req *http.Request, key string) {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	compat := NewCompatibleProvider("key-a", opts, CompatibleProviderConfig{ProviderName: "local", BaseURL: server.URL + "/v1", SetHeaders: setHeaders})
	surface := NewRootPassthrough(compat, opts, setHeaders, []string{"/models"})

	for _, endpoint := range []string{"health", "models", "health", "models"} {
		resp, err := surface.Passthrough(context.Background(), passthroughRequest(endpoint))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	var sent []string
	for _, req := range capture.All() {
		sent = append(sent, req.Path+" "+req.Header.Get("Authorization"))
	}
	assert.Equal(t, []string{
		"/health Bearer key-a",
		"/v1/models Bearer key-b",
		"/health Bearer key-a",
		"/v1/models Bearer key-b",
	}, sent)
}
