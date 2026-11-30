package trustedrouter

import (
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

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:   Registration,
		Type:           "trustedrouter",
		DefaultBaseURL: "https://api.trustedrouter.com/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			return newTestProvider(apiKey, baseURL, client, hooks)
		},
		NativeResponses: true,
		Embeddings:      true,
	})

	provider := New(providers.ProviderConfig{APIKey: "tr-test-key"}, providers.ProviderOptions{})
	providertest.AssertNoNativeSurfaces(t, provider)
	_, ok := any(provider).(core.NativeResponseLifecycleProvider)
	assert.False(t, ok, "provider should not implement core.NativeResponseLifecycleProvider")
}

func TestPassthroughSemanticEnricher(t *testing.T) {
	enricher := Registration.PassthroughSemanticEnricher
	require.NotNil(t, enricher)
	assert.Equal(t, "trustedrouter", enricher.ProviderType())
	assert.Nil(t, enricher.Enrich(nil, nil, nil))

	tests := []struct {
		endpoint      string
		wantOperation string
		wantGenAI     string
		wantLogPath   string
	}{
		{
			endpoint:      "chat/completions",
			wantOperation: "trustedrouter.chat_completions",
			wantGenAI:     "chat",
			wantLogPath:   "/v1/chat/completions",
		},
		{
			endpoint:      "responses",
			wantOperation: "trustedrouter.responses",
			wantGenAI:     "chat",
			wantLogPath:   "/v1/responses",
		},
		{
			endpoint:      "embeddings",
			wantOperation: "trustedrouter.embeddings",
			wantGenAI:     "embeddings",
			wantLogPath:   "/v1/embeddings",
		},
	}

	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			got := enricher.Enrich(nil, nil, &core.PassthroughRouteInfo{
				Provider:           "trustedrouter",
				NormalizedEndpoint: tt.endpoint,
			})
			require.NotNil(t, got)
			assert.Equal(t, tt.wantOperation, got.SemanticOperation)
			assert.Equal(t, tt.wantGenAI, got.GenAIOperation)
			assert.Equal(t, tt.wantLogPath, got.RequestLogPath)
		})
	}
}

func TestPassthrough_ForwardsOpaqueRequest(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)

	provider := newTestProvider("tr-test-key", server.URL, server.Client(), llmclient.Hooks{})
	resp, err := provider.Passthrough(t.Context(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "chat/completions",
		Headers:  http.Header{"Content-Type": {"application/json"}},
		Body:     io.NopCloser(strings.NewReader(`{"model":"trustedrouter/zdr","messages":[{"role":"user","content":"hi"}]}`)),
	})
	require.NoError(t, err)
	defer resp.Body.Close()

	req := capture.Last(t)
	assert.Equal(t, "/chat/completions", req.Path)
	assert.Equal(t, "Bearer tr-test-key", req.Header.Get("Authorization"))
	assert.Equal(t, "trustedrouter/zdr", req.JSON(t)["model"])
}

func newTestProvider(apiKey, baseURL string, httpClient *http.Client, hooks llmclient.Hooks) *Provider {
	opts := providertest.Options(hooks)
	opts.HTTPClient = httpClient
	return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts).(*Provider)
}
