package trustedrouter

import (
	"errors"
	"net/http"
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

func TestPassthrough_IsRefused(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "tr-test-key"}, providers.ProviderOptions{})
	passthrough, ok := provider.(core.PassthroughProvider)
	require.True(t, ok)

	resp, err := passthrough.Passthrough(t.Context(), &core.PassthroughRequest{Method: http.MethodGet, Endpoint: "models"})

	assert.Nil(t, resp)
	gatewayErr, ok := errors.AsType[*core.GatewayError](err)
	require.True(t, ok, "err = %T", err)
	assert.Equal(t, http.StatusBadRequest, gatewayErr.HTTPStatusCode())
}

func newTestProvider(apiKey, baseURL string, httpClient *http.Client, hooks llmclient.Hooks) *Provider {
	opts := providertest.Options(hooks)
	opts.HTTPClient = httpClient
	return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts).(*Provider)
}
