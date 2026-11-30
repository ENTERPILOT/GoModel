package trustedrouter

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

const modelsFixture = `{
	"data": [
		{
			"id": "anthropic/claude-sonnet-4.6",
			"name": " Anthropic: Claude Sonnet 4.6 ",
			"description": "Claude Sonnet 4.6 via TrustedRouter",
			"created": 1735689600,
			"context_length": 1000000,
			"architecture": {
				"input_modalities": ["text", "image"],
				"output_modalities": ["text"]
			},
			"top_provider": {
				"context_length": 1000000,
				"max_completion_tokens": 128000
			},
			"supported_parameters": ["tools", "tool_choice", "reasoning_effort", "structured_outputs", "response_format", "temperature"],
			"pricing": {
				"prompt": "0.000003165",
				"completion": "0.000015825",
				"input_cache_read": "0.0000003165",
				"tiers": [
					{
						"max_prompt_tokens": 200000,
						"prompt": "0.000003165",
						"completion": "0.000015825",
						"input_cache_read": "0.0000003165"
					},
					{
						"max_prompt_tokens": null,
						"prompt": "0.00000633",
						"completion": "0.0000237375",
						"input_cache_read": "0.000000633"
					}
				]
			},
			"trustedrouter": {
				"supports_chat": true,
				"supports_responses": true,
				"supports_embeddings": false
			}
		},
		{
			"id": "trustedrouter/free",
			"name": "TrustedRouter Free",
			"context_length": 128000,
			"architecture": {
				"input_modalities": ["text"],
				"output_modalities": ["text"]
			},
			"pricing": {"prompt": "0", "completion": "0"},
			"trustedrouter": {
				"supports_chat": true,
				"supports_responses": true,
				"supports_embeddings": false
			}
		},
		{
			"id": "trustedrouter/polyphemus-1.0",
			"name": "TrustedRouter Polyphemus 1.0",
			"top_provider": {"context_length": 200000},
			"architecture": {"output_modalities": ["text"]},
			"trustedrouter": {
				"supports_chat": false,
				"supports_responses": true,
				"supports_embeddings": false
			}
		},
		{
			"id": "openai/text-embedding-3-small",
			"name": "OpenAI Text Embedding 3 Small",
			"context_length": 8191,
			"architecture": {
				"input_modalities": ["text"],
				"output_modalities": ["text"]
			},
			"pricing": {"prompt": "0.0000000211", "completion": "0"},
			"trustedrouter": {
				"supports_chat": false,
				"supports_responses": false,
				"supports_embeddings": true
			}
		},
		{
			"id": "bytedance/seedance-2.0",
			"architecture": {"output_modalities": ["video"]},
			"trustedrouter": {
				"supports_chat": false,
				"supports_responses": false,
				"supports_embeddings": false
			}
		},
		{
			"id": "voyage/rerank-2",
			"architecture": {"output_modalities": ["scores"]},
			"trustedrouter": {
				"supports_chat": false,
				"supports_responses": false,
				"supports_embeddings": false
			}
		},
		{
			"id": "decisionmodelsio/s1-fast",
			"architecture": {"output_modalities": ["decision"]},
			"trustedrouter": {
				"supports_chat": false,
				"supports_responses": false,
				"supports_embeddings": false
			}
		},
		{
			"id": "openai/whisper-1",
			"architecture": {"output_modalities": ["transcription"]},
			"trustedrouter": {
				"supports_chat": false,
				"supports_responses": false,
				"supports_embeddings": false
			}
		},
		{
			"id": "fallback/modality-chat",
			"architecture": {"output_modalities": ["text"]},
			"trustedrouter": {}
		},
		{
			"id": "fallback/modality-video",
			"architecture": {"output_modalities": ["video"]}
		},
		{
			"id": "   "
		},
		{
			"id": "minimal/model",
			"owned_by": "custom-owner"
		}
	]
}`

func listModels(t *testing.T, body string) map[string]core.Model {
	t.Helper()
	server, capture := providertest.JSONServer(t, http.StatusOK, body)
	provider := newTestProvider("tr-test-key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "list", resp.Object)

	req := capture.Last(t)
	assert.Equal(t, http.MethodGet, req.Method)
	assert.Equal(t, "/models", req.Path)
	assert.Equal(t, "Bearer tr-test-key", req.Header.Get("Authorization"))

	byID := make(map[string]core.Model, len(resp.Data))
	for _, model := range resp.Data {
		byID[model.ID] = model
	}
	return byID
}

func TestListModels_FiltersUnservableEntries(t *testing.T) {
	models := listModels(t, modelsFixture)

	ids := make([]string, 0, len(models))
	for id := range models {
		ids = append(ids, id)
	}
	assert.ElementsMatch(t, []string{
		"anthropic/claude-sonnet-4.6",
		"trustedrouter/free",
		"trustedrouter/polyphemus-1.0",
		"openai/text-embedding-3-small",
		"fallback/modality-chat",
		"minimal/model",
	}, ids)
}

func TestListModels_NormalizesMetadataAndPricing(t *testing.T) {
	models := listModels(t, modelsFixture)

	claude := models["anthropic/claude-sonnet-4.6"]
	assert.Equal(t, "model", claude.Object)
	assert.Equal(t, "trustedrouter", claude.OwnedBy)
	assert.Equal(t, int64(1735689600), claude.Created)
	require.NotNil(t, claude.Metadata)
	assert.Equal(t, "Anthropic: Claude Sonnet 4.6", claude.Metadata.DisplayName)
	assert.Equal(t, "Claude Sonnet 4.6 via TrustedRouter", claude.Metadata.Description)
	assert.Equal(t, []string{"chat", "responses"}, claude.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, claude.Metadata.Categories)
	require.NotNil(t, claude.Metadata.ContextWindow)
	assert.Equal(t, 1000000, *claude.Metadata.ContextWindow)
	require.NotNil(t, claude.Metadata.MaxOutputTokens)
	assert.Equal(t, 128000, *claude.Metadata.MaxOutputTokens)
	assert.True(t, claude.Metadata.Capabilities["function_calling"])
	assert.True(t, claude.Metadata.Capabilities["tool_choice"])
	assert.True(t, claude.Metadata.Capabilities["reasoning"])
	assert.True(t, claude.Metadata.Capabilities["structured_output"])
	assert.True(t, claude.Metadata.Capabilities["json_mode"])
	assert.True(t, claude.Metadata.Capabilities["vision"])
	assert.NotContains(t, claude.Metadata.Capabilities, "temperature")

	require.NotNil(t, claude.Metadata.Pricing)
	assert.Equal(t, "USD", claude.Metadata.Pricing.Currency)
	require.NotNil(t, claude.Metadata.Pricing.InputPerMtok)
	assert.Equal(t, 3.165, *claude.Metadata.Pricing.InputPerMtok)
	require.NotNil(t, claude.Metadata.Pricing.OutputPerMtok)
	assert.Equal(t, 15.825, *claude.Metadata.Pricing.OutputPerMtok)
	require.NotNil(t, claude.Metadata.Pricing.CachedInputPerMtok)
	assert.Equal(t, 0.3165, *claude.Metadata.Pricing.CachedInputPerMtok)
	assert.Nil(t, claude.Metadata.Pricing.CacheWritePerMtok)

	require.Len(t, claude.Metadata.Pricing.Tiers, 2)
	require.NotNil(t, claude.Metadata.Pricing.Tiers[0].UpToTokens)
	assert.Equal(t, 200000.0, *claude.Metadata.Pricing.Tiers[0].UpToTokens)
	require.NotNil(t, claude.Metadata.Pricing.Tiers[0].InputPerMtok)
	assert.Equal(t, 3.165, *claude.Metadata.Pricing.Tiers[0].InputPerMtok)
	require.NotNil(t, claude.Metadata.Pricing.Tiers[1].UpToTokens)
	assert.Equal(t, 1000000.0, *claude.Metadata.Pricing.Tiers[1].UpToTokens)
	require.NotNil(t, claude.Metadata.Pricing.Tiers[1].InputPerMtok)
	assert.Equal(t, 6.33, *claude.Metadata.Pricing.Tiers[1].InputPerMtok)
	require.NotNil(t, claude.Metadata.Pricing.Tiers[1].OutputPerMtok)
	assert.Equal(t, 23.7375, *claude.Metadata.Pricing.Tiers[1].OutputPerMtok)
	require.NotNil(t, claude.Metadata.Pricing.Tiers[1].CachedInputPerMtok)
	assert.Equal(t, 0.633, *claude.Metadata.Pricing.Tiers[1].CachedInputPerMtok)

	freeModel := models["trustedrouter/free"]
	require.NotNil(t, freeModel.Metadata)
	require.NotNil(t, freeModel.Metadata.Pricing)
	require.NotNil(t, freeModel.Metadata.Pricing.InputPerMtok)
	assert.Equal(t, 0.0, *freeModel.Metadata.Pricing.InputPerMtok)
	require.NotNil(t, freeModel.Metadata.Pricing.OutputPerMtok)
	assert.Equal(t, 0.0, *freeModel.Metadata.Pricing.OutputPerMtok)

	responsesOnly := models["trustedrouter/polyphemus-1.0"]
	require.NotNil(t, responsesOnly.Metadata)
	assert.Equal(t, []string{"responses"}, responsesOnly.Metadata.Modes)
	require.NotNil(t, responsesOnly.Metadata.ContextWindow)
	assert.Equal(t, 200000, *responsesOnly.Metadata.ContextWindow)

	embedding := models["openai/text-embedding-3-small"]
	require.NotNil(t, embedding.Metadata)
	assert.Equal(t, []string{"embedding"}, embedding.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryEmbedding}, embedding.Metadata.Categories)
	require.NotNil(t, embedding.Metadata.Pricing)
	require.NotNil(t, embedding.Metadata.Pricing.InputPerMtok)
	assert.Equal(t, 0.0211, *embedding.Metadata.Pricing.InputPerMtok)

	fallbackChat := models["fallback/modality-chat"]
	require.NotNil(t, fallbackChat.Metadata)
	assert.Equal(t, []string{"chat", "responses"}, fallbackChat.Metadata.Modes)

	minimal := models["minimal/model"]
	assert.Equal(t, "custom-owner", minimal.OwnedBy)
	assert.Nil(t, minimal.Metadata)
}

func TestListModels_ReturnsUpstreamError(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusServiceUnavailable, `{"error":{"message":"catalog unavailable"}}`)
	provider := newTestProvider("tr-test-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ListModels(t.Context())
	require.Error(t, err)

	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusServiceUnavailable, gatewayErr.StatusCode)
}

func TestModelPricing_HandlesInvalidAndPartialRates(t *testing.T) {
	var absent *modelPricing
	assert.Nil(t, absent.toCore(0))
	assert.Nil(t, (&modelPricing{Prompt: "-1", Completion: "NaN"}).toCore(0))
	assert.Nil(t, (&modelPricing{Prompt: "Inf", Completion: ""}).toCore(0))

	cacheOnly := (&modelPricing{InputCacheRead: "0.0000005"}).toCore(0)
	require.NotNil(t, cacheOnly)
	assert.Nil(t, cacheOnly.InputPerMtok)
	assert.Nil(t, cacheOnly.OutputPerMtok)
	require.NotNil(t, cacheOnly.CachedInputPerMtok)
	assert.Equal(t, 0.5, *cacheOnly.CachedInputPerMtok)

	got := (&modelPricing{
		Prompt:          "0.000001",
		InputCacheWrite: "0.00000125",
		Tiers: []modelPricingTier{
			{MaxPromptTokens: new(199999), Prompt: "0.000001"},
			{Prompt: "0.000002"},
		},
	}).toCore(0)
	require.NotNil(t, got)
	require.NotNil(t, got.InputPerMtok)
	assert.Equal(t, 1.0, *got.InputPerMtok)
	assert.Nil(t, got.OutputPerMtok)
	assert.Nil(t, got.CachedInputPerMtok)
	require.NotNil(t, got.CacheWritePerMtok)
	assert.Equal(t, 1.25, *got.CacheWritePerMtok)
	require.Len(t, got.Tiers, 2)
	require.NotNil(t, got.Tiers[0].UpToTokens)
	assert.Equal(t, 199999.0, *got.Tiers[0].UpToTokens)
	require.NotNil(t, got.Tiers[1].UpToTokens)
	assert.Equal(t, 200000.0, *got.Tiers[1].UpToTokens)
}
