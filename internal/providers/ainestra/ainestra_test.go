package ainestra

import (
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:    Registration,
		Type:            "ainestra",
		DefaultBaseURL:  "https://api.ainestracloud.com/v1",
		NativeResponses: true,
		Embeddings:      false,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	provider := New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{})
	providertest.AssertNoNativeSurfaces(t, provider)
	_, lifecycle := provider.(core.NativeResponseLifecycleProvider)
	assert.False(t, lifecycle)
}

func TestResponsesBackground(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields string
		reject bool
	}{
		{"background", `"background":true`, true},
		{"first", `"background":true,"background":false`, true},
		{"last", `"background":false,"background":true`, true},
		{"duplicate false and null", `"background":false,"background":null`, true},
		{"duplicate false", `"background":false,"background":false`, true},
		{"foreground", `"background":false`, false},
		{"mixed case", `"Background":true`, true},
		{"uppercase", `"BACKGROUND":true`, true},
		{"nonboolean", `"background":"true"`, true},
		{"absent", `"custom_field":true`, false},
		{"null", `"background":null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{"id":"resp_test","status":"completed"}`)
			provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
			var req core.ResponsesRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"test","input":"hi",`+tc.fields+`}`), &req))
			_, err := provider.Responses(t.Context(), &req)
			stream, streamErr := provider.StreamResponses(t.Context(), &req)
			if stream != nil {
				defer stream.Close()
			}
			if tc.reject {
				assert.Zero(t, capture.Count())
				for _, got := range []error{err, streamErr} {
					var invalid *core.GatewayError
					require.ErrorAs(t, got, &invalid)
					assert.Equal(t, http.StatusBadRequest, invalid.StatusCode)
					assert.Contains(t, invalid.Message, "background")
				}
				return
			}
			require.NoError(t, err)
			require.NoError(t, streamErr)
			assert.Equal(t, 2, capture.Count())
		})
	}
}

func TestPassthroughIsRefused(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	passthrough, ok := provider.(core.PassthroughProvider)
	require.True(t, ok)
	resp, err := passthrough.Passthrough(t.Context(), &core.PassthroughRequest{Method: http.MethodGet, Endpoint: "/models"})
	assert.Nil(t, resp)
	var invalid *core.GatewayError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, http.StatusBadRequest, invalid.StatusCode)
	assert.Zero(t, capture.Count())
}
