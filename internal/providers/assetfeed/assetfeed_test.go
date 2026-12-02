package assetfeed

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newProvider(baseURL string) core.Provider {
	return New(providers.ProviderConfig{APIKey: "test-key", BaseURL: baseURL}, providers.ProviderOptions{})
}

// AssetFeed chat (OCR) is non-streaming only, and its models list sits under /models.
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
		Embeddings:  true,
		NoStreaming: true,
	})
}

func TestRegistration(t *testing.T) {
	assert.Equal(t, "assetfeed", Registration.Type)
	assert.Equal(t, "https://api.assetfeed.com/api/v1/models", Registration.Discovery.DefaultBaseURL)
	providertest.AssertNoNativeSurfaces(t, newProvider(""))
}

func TestChatCompletionReachesUpstream(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	_, err := newProvider(server.URL).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "assetfeed/assetfeed-ocr-v1",
		Messages: []core.Message{{Role: "user", Content: providertest.Prompt}},
	})
	require.NoError(t, err)
	req := capture.Last(t)
	assert.Equal(t, "/chat/completions", req.Path)
	assert.Equal(t, "Bearer test-key", req.Header.Get("Authorization"))
}

func TestEmbeddingsForwardsDimensionsAndExtraFields(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.EmbeddingsJSON)
	var in core.EmbeddingRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"assetfeed/assetfeed-embed-v1","input":["a","b"],"dimensions":512,"input_type":"query"}`), &in))
	_, err := newProvider(server.URL).Embeddings(context.Background(), &in)
	require.NoError(t, err)
	req := capture.Last(t)
	assert.Equal(t, "/embeddings", req.Path)
	sent := req.JSON(t)
	assert.EqualValues(t, 512, sent["dimensions"])
	assert.Equal(t, "query", sent["input_type"])
}

func TestStreamingIsRejectedWithoutUpstreamCall(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newProvider(server.URL)
	_, err := provider.StreamChatCompletion(context.Background(), &core.ChatRequest{Model: "assetfeed/assetfeed-ocr-v1"})
	providertest.AssertUnsupported(t, err)
	_, err = provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "assetfeed/assetfeed-ocr-v1"})
	providertest.AssertUnsupported(t, err)
	assert.Zero(t, capture.Count())
}

func TestListModelsSetsModesAndDropsReranker(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"assetfeed/assetfeed-rerank-v1"},
		{"id":"assetfeed/assetfeed-ocr-v1"},
		{"id":"assetfeed/assetfeed-embed-v1"}
	]}`)
	models, err := newProvider(server.URL).ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, models.Data, 2)
	assert.Equal(t, "assetfeed/assetfeed-ocr-v1", models.Data[0].ID)
	assert.Equal(t, []string{"chat"}, models.Data[0].Metadata.Modes)
	assert.Equal(t, "assetfeed/assetfeed-embed-v1", models.Data[1].ID)
	assert.Equal(t, []core.ModelCategory{core.CategoryEmbedding}, models.Data[1].Metadata.Categories)
}
