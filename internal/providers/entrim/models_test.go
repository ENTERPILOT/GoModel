package entrim

import (
	"context"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModels_PreservesLimitsAndPricing(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"object":"list",
		"data":[
			{"id":"   "},
			{
				"id":"zai-org/GLM-5.3-Flash",
				"object":"model",
				"owned_by":"openai",
				"created":1677610602,
				"max_input_tokens":1048576,
				"max_output_tokens":131072,
				"status":"stable",
				"pricing":{"prompt":"0.0000001","completion":"0.00000035","input_cache_read":"0.0000000175"}
			},
			{
				"id":"Qwen/Qwen3-Embedding-8B",
				"object":"model",
				"owned_by":"openai",
				"max_input_tokens":32768,
				"status":"stable",
				"pricing":{"prompt":"0.00000001","completion":"0","input_cache_read":"0"}
			},
			{
				"id":"old-model",
				"object":"model",
				"status":"retired",
				"pricing":{"prompt":"0.0000001","completion":"0.0000001"}
			},
			{
				"id":"minimal-model",
				"object":"model"
			}
		]
	}`)
	provider := newTestProvider("entrim-key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)

	req := capture.Last(t)
	assert.Equal(t, http.MethodGet, req.Method)
	assert.Equal(t, "/models", req.Path)
	assert.Equal(t, "Bearer entrim-key", req.Header.Get("Authorization"))

	byID := map[string]core.Model{}
	for _, model := range resp.Data {
		byID[model.ID] = model
	}
	require.Len(t, byID, 3, "blank IDs and retired models are dropped")

	chat := byID["zai-org/GLM-5.3-Flash"]
	require.NotNil(t, chat.Metadata)
	assert.Equal(t, []string{"chat", "responses"}, chat.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, chat.Metadata.Categories)
	require.NotNil(t, chat.Metadata.ContextWindow)
	assert.Equal(t, 1048576, *chat.Metadata.ContextWindow)
	require.NotNil(t, chat.Metadata.MaxOutputTokens)
	assert.Equal(t, 131072, *chat.Metadata.MaxOutputTokens)
	require.NotNil(t, chat.Metadata.Pricing)
	assert.Equal(t, "USD", chat.Metadata.Pricing.Currency)
	require.NotNil(t, chat.Metadata.Pricing.InputPerMtok)
	assert.InDelta(t, 0.1, *chat.Metadata.Pricing.InputPerMtok, 1e-12)
	require.NotNil(t, chat.Metadata.Pricing.OutputPerMtok)
	assert.InDelta(t, 0.35, *chat.Metadata.Pricing.OutputPerMtok, 1e-12)
	require.NotNil(t, chat.Metadata.Pricing.CachedInputPerMtok)
	assert.InDelta(t, 0.0175, *chat.Metadata.Pricing.CachedInputPerMtok, 1e-12)

	embedding := byID["Qwen/Qwen3-Embedding-8B"]
	require.NotNil(t, embedding.Metadata)
	assert.Equal(t, []string{"embedding"}, embedding.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryEmbedding}, embedding.Metadata.Categories)
	require.NotNil(t, embedding.Metadata.ContextWindow)
	assert.Equal(t, 32768, *embedding.Metadata.ContextWindow)
	require.NotNil(t, embedding.Metadata.Pricing)
	require.NotNil(t, embedding.Metadata.Pricing.InputPerMtok)
	assert.InDelta(t, 0.01, *embedding.Metadata.Pricing.InputPerMtok, 1e-12)
	require.NotNil(t, embedding.Metadata.Pricing.OutputPerMtok)
	assert.Equal(t, 0.0, *embedding.Metadata.Pricing.OutputPerMtok)

	minimal := byID["minimal-model"]
	require.NotNil(t, minimal.Metadata)
	assert.Equal(t, []string{"chat", "responses"}, minimal.Metadata.Modes)
	assert.Nil(t, minimal.Metadata.Pricing)
	assert.Nil(t, minimal.Metadata.ContextWindow)
	assert.Nil(t, minimal.Metadata.MaxOutputTokens)
}

func TestListModels_ReturnsUpstreamError(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusServiceUnavailable, `{"error":{"message":"catalog unavailable"}}`)
	provider := newTestProvider("entrim-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ListModels(context.Background())
	require.Error(t, err)

	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusServiceUnavailable, gatewayErr.StatusCode)
}
