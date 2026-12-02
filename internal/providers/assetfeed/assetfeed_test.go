package assetfeed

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
		Type:           "assetfeed",
		DefaultBaseURL: "https://api.assetfeed.com/api/v1/models",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
		Embeddings: true,
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsSetsModesAndDropsReranker(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"assetfeed/assetfeed-rerank-v1"},
		{"id":"assetfeed/assetfeed-ocr-v1"},
		{"id":"assetfeed/assetfeed-embed-v1"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	models, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, models.Data, 2)
	assert.Equal(t, "assetfeed/assetfeed-ocr-v1", models.Data[0].ID)
	assert.Equal(t, []string{"chat"}, models.Data[0].Metadata.Modes)
	assert.Equal(t, "assetfeed/assetfeed-embed-v1", models.Data[1].ID)
	assert.Equal(t, []core.ModelCategory{core.CategoryEmbedding}, models.Data[1].Metadata.Categories)
}
