package nvidianim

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

// NVIDIA NIM is the shared chat-centric adapter unchanged, so the shared
// contract covers chat, embeddings, Responses via chat, and passthrough.
func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:   Registration,
		Type:           "nvidia-nim",
		DefaultBaseURL: "https://integrate.api.nvidia.com/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
		Embeddings: true,
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "nvapi-test"}, providers.ProviderOptions{}))
}

// NVIDIA's retrieval models reject an embeddings request without input_type,
// which is not an OpenAI field, so it must reach the upstream as sent.
func TestEmbeddingsForwardsInputType(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.EmbeddingsJSON)
	provider := New(providers.ProviderConfig{APIKey: "nvapi-test", BaseURL: server.URL}, providers.ProviderOptions{})

	var req core.EmbeddingRequest
	require.NoError(t, req.UnmarshalJSON([]byte(`{"model":"nvidia/nemotron-3.5-embed-1b","input":"hi","input_type":"query","truncate":"END"}`)))
	_, err := provider.Embeddings(t.Context(), &req)
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/embeddings", sent.Path)
	body := sent.JSON(t)
	assert.Equal(t, "query", body["input_type"])
	assert.Equal(t, "END", body["truncate"])
}
