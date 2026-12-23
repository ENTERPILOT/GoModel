package hopscotch

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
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
		Type:           "hopscotch",
		DefaultBaseURL: "https://api.hopscotchlabs.ai/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
		Embeddings: true,
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsKeepsChatAndEmbeddingModels(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"z-ai/glm-5.3","object":"model","uniblock":{"endpoint_families":["chat_completions"]}},
		{"id":"openai-main/gpt-5.5","object":"model","uniblock":{"endpoint_families":["chat_completions","responses"]}},
		{"id":"cohere/embed-english-v3.0","object":"model","uniblock":{"endpoint_families":["embeddings"]}},
		{"id":"openai-main/gpt-image-2","object":"model","uniblock":{"endpoint_families":["image_generations"]}},
		{"id":"org/unlabeled","object":"model"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	models, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "/models", capture.Last(t).Path)
	modes := make(map[string][]string, len(models.Data))
	categories := make(map[string][]core.ModelCategory, len(models.Data))
	ids := make([]string, 0, len(models.Data))
	for _, model := range models.Data {
		ids = append(ids, model.ID)
		require.NotNil(t, model.Metadata)
		modes[model.ID] = model.Metadata.Modes
		categories[model.ID] = model.Metadata.Categories
	}
	assert.Equal(t, []string{"z-ai/glm-5.3", "openai-main/gpt-5.5", "cohere/embed-english-v3.0", "org/unlabeled"}, ids)
	for _, id := range []string{"z-ai/glm-5.3", "openai-main/gpt-5.5", "org/unlabeled"} {
		assert.Equal(t, []string{"chat"}, modes[id], id)
		assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, categories[id], id)
	}
	assert.Equal(t, []string{"embedding"}, modes["cohere/embed-english-v3.0"])
	assert.Equal(t, []core.ModelCategory{core.CategoryEmbedding}, categories["cohere/embed-english-v3.0"])
}

func TestEmbeddingsForwardsPinnedModelAndDimensions(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.EmbeddingsJSON)
	var in core.EmbeddingRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"deepinfra/Qwen3-Embedding-8B","input":["a","b"],"dimensions":256}`), &in))
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	_, err := provider.Embeddings(t.Context(), &in)
	require.NoError(t, err)
	request := capture.Last(t)
	assert.Equal(t, "/embeddings", request.Path)
	assert.Equal(t, "Bearer test-key", request.Header.Get("Authorization"))
	sent := request.JSON(t)
	assert.Equal(t, "deepinfra/Qwen3-Embedding-8B", sent["model"])
	assert.EqualValues(t, 256, sent["dimensions"])
}

func TestListModelsKeepsListingMetadata(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"z-ai/glm-5.3","object":"model","owned_by":"Zhipu AI","uniblock":{
			"display_name":"GLM-5.3","endpoint_families":["chat_completions"],
			"context_window_tokens":1000000,"max_output_tokens":128000,"currency_code":"USD",
			"input_rate_thousandths":1400,"output_rate_thousandths":4400,"cache_read_rate_thousandths":260,
			"capabilities":{"streaming":"unknown","tools":"yes","json_mode":"unknown","vision":"no","audio":"unknown"}}},
		{"id":"org/unpriced","object":"model","uniblock":{"endpoint_families":["chat_completions"],
			"input_rate_thousandths":null,"output_rate_thousandths":null,"capabilities":{"tools":"unknown"}}}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	models, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, models.Data, 2)

	glm := models.Data[0].Metadata
	require.NotNil(t, glm)
	assert.Equal(t, "GLM-5.3", glm.DisplayName)
	require.NotNil(t, glm.ContextWindow)
	assert.Equal(t, 1000000, *glm.ContextWindow)
	require.NotNil(t, glm.MaxOutputTokens)
	assert.Equal(t, 128000, *glm.MaxOutputTokens)
	require.NotNil(t, glm.Pricing)
	assert.Equal(t, "USD", glm.Pricing.Currency)
	require.NotNil(t, glm.Pricing.InputPerMtok)
	assert.InDelta(t, 1.4, *glm.Pricing.InputPerMtok, 1e-9)
	require.NotNil(t, glm.Pricing.OutputPerMtok)
	assert.InDelta(t, 4.4, *glm.Pricing.OutputPerMtok, 1e-9)
	require.NotNil(t, glm.Pricing.CachedInputPerMtok)
	assert.InDelta(t, 0.26, *glm.Pricing.CachedInputPerMtok, 1e-9)
	assert.Nil(t, glm.Pricing.CacheWritePerMtok)
	assert.Equal(t, map[string]bool{"function_calling": true, "vision": false}, glm.Capabilities)

	unpriced := models.Data[1].Metadata
	require.NotNil(t, unpriced)
	assert.Nil(t, unpriced.Pricing)
	assert.Nil(t, unpriced.ContextWindow)
	assert.Nil(t, unpriced.Capabilities)
}

func TestListModelsMarksMissingEndpointUnsupported(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		server, _ := providertest.JSONServer(t, status, `{"error":{"message":"not found"}}`)
		provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
		_, err := provider.ListModels(t.Context())
		require.Error(t, err)
		assert.ErrorIs(t, err, core.ErrModelListingUnsupported, "status %d", status)
	}

	server, _ := providertest.JSONServer(t, http.StatusUnauthorized, `{"error":{"message":"bad key"}}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	_, err := provider.ListModels(t.Context())
	require.Error(t, err)
	assert.NotErrorIs(t, err, core.ErrModelListingUnsupported)
}

func TestPassthroughKeepsPinnedModelID(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	passthrough, ok := provider.(core.PassthroughProvider)
	require.True(t, ok)
	resp, err := passthrough.Passthrough(t.Context(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "/chat/completions",
		Body:     io.NopCloser(strings.NewReader(`{"model":"z-ai/glm-5.3","messages":[{"role":"user","content":"hi"}]}`)),
	})
	require.NoError(t, err)
	defer resp.Body.Close()
	request := capture.Last(t)
	assert.Equal(t, "Bearer test-key", request.Header.Get("Authorization"))
	assert.Equal(t, "z-ai/glm-5.3", request.JSON(t)["model"])
}
