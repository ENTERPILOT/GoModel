package primeintellect

import (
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
		Type:           "primeintellect",
		DefaultBaseURL: "https://api.pinference.ai/api/v1",
		Embeddings:     true,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsKeepsCatalogDetailsAndClassifiesDecisionModels(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"PrimeIntellect/INTELLECT-4","object":"model","created":1797552000,"owned_by":"","display_name":"INTELLECT-4",
		 "context_length":1048576,"max_output_length":131072,
		 "input_modalities":["text"],"output_modalities":["text"],
		 "supported_parameters":["tools","reasoning"],
		 "pricing":{"input_usd_per_mtok":0.1,"output_usd_per_mtok":0.4,"cache_read_usd_per_mtok":0.01,"cache_write_usd_per_mtok":0.1}},
		{"id":"cloudflare/clef","object":"model","display_name":"Clef",
		 "context_length":65536,"input_modalities":["text","image"],"output_modalities":["decisions"],
		 "pricing":{"input_usd_per_mtok":0.24,"output_usd_per_mtok":0,"cache_read_usd_per_mtok":0.024,"cache_write_usd_per_mtok":0.24}},
		{"id":"typesafe-ai/jev","object":"model","display_name":"Jev",
		 "context_length":32000,"input_modalities":["text"],"output_modalities":["decisions"],
		 "pricing":{"input_usd_per_mtok":0.09,"output_usd_per_mtok":0}},
		{"id":"qwen/qwen3-embedding-8b","object":"model","display_name":"Qwen3 Embedding 8B",
		 "context_length":32768,"input_modalities":["text"],"output_modalities":["embeddings"],
		 "pricing":{"input_usd_per_mtok":0.01,"output_usd_per_mtok":0}},
		{"id":"qwen/qwen3-reranker-8b","object":"model","output_modalities":["rerank"]},
		{"id":"openai/whisper-large-v3-turbo","object":"model","output_modalities":["transcription"]},
		{"id":"anthropic/claude-sonnet-5","object":"model","pricing":{"input_usd_per_mtok":2,"output_usd_per_mtok":10}}
	]}`)

	provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{})
	list, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	sent := capture.Last(t)
	assert.Equal(t, "/api/v1/models", sent.Path)
	assert.Equal(t, "Bearer prime-key", sent.Header.Get("Authorization"))

	require.Len(t, list.Data, 5)

	chat := list.Data[0]
	assert.Equal(t, "PrimeIntellect/INTELLECT-4", chat.ID)
	assert.Equal(t, "primeintellect", chat.OwnedBy)
	require.NotNil(t, chat.Metadata)
	assert.Equal(t, "INTELLECT-4", chat.Metadata.DisplayName)
	assert.Equal(t, []string{"chat"}, chat.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, chat.Metadata.Categories)
	assert.Equal(t, new(1048576), chat.Metadata.ContextWindow)
	assert.Equal(t, new(131072), chat.Metadata.MaxOutputTokens)
	assert.Equal(t, map[string]bool{"function_calling": true, "reasoning": true}, chat.Metadata.Capabilities)
	assert.Equal(t, &core.ModelPricing{
		Currency:           "USD",
		InputPerMtok:       new(0.1),
		OutputPerMtok:      new(0.4),
		CachedInputPerMtok: new(0.01),
		CacheWritePerMtok:  new(0.1),
	}, chat.Metadata.Pricing)

	clef := list.Data[1]
	assert.Equal(t, "cloudflare/clef", clef.ID)
	require.NotNil(t, clef.Metadata)
	assert.Empty(t, clef.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryUtility}, clef.Metadata.Categories)
	assert.Equal(t, map[string]bool{"vision": true}, clef.Metadata.Capabilities)
	assert.Equal(t, new(65536), clef.Metadata.ContextWindow)

	jev := list.Data[2]
	assert.Equal(t, "typesafe-ai/jev", jev.ID)
	require.NotNil(t, jev.Metadata)
	assert.Empty(t, jev.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryUtility}, jev.Metadata.Categories)
	assert.Equal(t, map[string]bool{"vision": false}, jev.Metadata.Capabilities)

	embed := list.Data[3]
	assert.Equal(t, "qwen/qwen3-embedding-8b", embed.ID)
	require.NotNil(t, embed.Metadata)
	assert.Equal(t, []string{"embedding"}, embed.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryEmbedding}, embed.Metadata.Categories)

	gateway := list.Data[4]
	assert.Equal(t, "anthropic/claude-sonnet-5", gateway.ID)
	require.NotNil(t, gateway.Metadata)
	assert.Equal(t, &core.ModelPricing{Currency: "USD", InputPerMtok: new(2.0), OutputPerMtok: new(10.0)}, gateway.Metadata.Pricing)
}

func TestListModelsMarksMissingEndpoint(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusNotFound, `{"error":{"message":"not found"}}`)
	provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL}, providertest.Options(llmclient.Hooks{}))
	_, err := provider.ListModels(t.Context())
	assert.ErrorIs(t, err, core.ErrModelListingUnsupported)
}
