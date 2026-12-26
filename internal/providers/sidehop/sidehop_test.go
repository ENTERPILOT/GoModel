package sidehop

import (
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:   Registration,
		Type:           "sidehop",
		DefaultBaseURL: "https://api.sidehop.com/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsKeepsCatalogDetails(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"deepseek-v4.1-flash-1214-uncensored","object":"model","created":1797206400,"owned_by":"DeepSeek",
		 "context_length":1000000,"pricing":{"input":0.12,"output":0.51,"unit":"USD per 1M tokens"},
		 "endpoint":"/v1/chat/completions","capabilities":{"tool_calls":true,"streaming":true}},
		{"id":"venice-uncensored-1.2","object":"model","owned_by":"Venice",
		 "endpoint":"/v1/chat/completions","capabilities":{"tool_calls":false,"streaming":true}},
		{"id":"jev-1.14","endpoint":"/v1/decisions","pricing":{"input":0.04,"output":0}},
		{"id":" ","endpoint":"/v1/chat/completions"},
		{"id":"plain"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL + "/v1"}, providers.ProviderOptions{})
	list, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	sent := capture.Last(t)
	assert.Equal(t, "/v1/models", sent.Path)
	assert.Equal(t, "Bearer test-key", sent.Header.Get("Authorization"))

	require.Len(t, list.Data, 3)
	full := list.Data[0]
	assert.Equal(t, "deepseek-v4.1-flash-1214-uncensored", full.ID)
	assert.Equal(t, "DeepSeek", full.OwnedBy)
	assert.Equal(t, int64(1797206400), full.Created)
	require.NotNil(t, full.Metadata)
	assert.Equal(t, []string{"chat"}, full.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, full.Metadata.Categories)
	assert.Equal(t, new(1000000), full.Metadata.ContextWindow)
	assert.Equal(t, map[string]bool{"function_calling": true, "streaming": true}, full.Metadata.Capabilities)
	assert.Equal(t, &core.ModelPricing{Currency: "USD", InputPerMtok: new(0.12), OutputPerMtok: new(0.51)}, full.Metadata.Pricing)

	noTools := list.Data[1]
	assert.Equal(t, "venice-uncensored-1.2", noTools.ID)
	require.NotNil(t, noTools.Metadata)
	assert.Equal(t, map[string]bool{"function_calling": false, "streaming": true}, noTools.Metadata.Capabilities)
	assert.Nil(t, noTools.Metadata.Pricing)

	plain := list.Data[2]
	assert.Equal(t, "plain", plain.ID)
	assert.Equal(t, "model", plain.Object)
	require.NotNil(t, plain.Metadata)
	assert.Nil(t, plain.Metadata.ContextWindow)
	assert.Nil(t, plain.Metadata.Capabilities)
}

func TestListModelsReturnsUpstreamError(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusUnauthorized, `{"error":{"message":"invalid key"}}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providertest.Options(llmclient.Hooks{}))
	_, err := provider.ListModels(t.Context())
	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusUnauthorized, gatewayErr.StatusCode)
}

func TestListModelsMarksMissingEndpoint(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusNotFound, `{"error":{"message":"not found"}}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providertest.Options(llmclient.Hooks{}))
	_, err := provider.ListModels(t.Context())
	assert.ErrorIs(t, err, core.ErrModelListingUnsupported)
}
