package gmicloud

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
		Type:           "gmicloud",
		DefaultBaseURL: "https://api.gmi-serving.com/v1",
		Embeddings:     true,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsMarksChatModels(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"openai/gpt-5.5","object":"model"},
		{"id":"laion/CLIP-ViT-B-32-laion2B-s34B-b79K","object":"model"},
		{"id":"example/text-embedding","object":"model"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	list, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, list.Data, 3)
	require.NotNil(t, list.Data[0].Metadata)
	assert.Equal(t, []string{"chat"}, list.Data[0].Metadata.Modes)
	assert.Equal(t, core.CategoriesForModes([]string{"chat"}), list.Data[0].Metadata.Categories)
	assert.Nil(t, list.Data[1].Metadata, "CLIP is an embedding model")
	assert.Nil(t, list.Data[2].Metadata)
}
