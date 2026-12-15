package straitly

import (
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
		Type:           "straitly",
		DefaultBaseURL: "https://api.straitly.ai/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsMarksChatModels(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"data":[
		{"id":"claude-sonnet-5-5"},
		{"id":"z-ai/glm-5.3","metadata":{"description":"GLM 5.3"}}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	models, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, models.Data, 2)
	for _, model := range models.Data {
		require.NotNil(t, model.Metadata)
		assert.Equal(t, []string{"chat"}, model.Metadata.Modes)
		assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, model.Metadata.Categories)
	}
	assert.Equal(t, "GLM 5.3", models.Data[1].Metadata.Description)
}

func TestPassthroughKeepsVendorPrefixedModelID(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	passthrough, ok := provider.(core.PassthroughProvider)
	require.True(t, ok)
	resp, err := passthrough.Passthrough(t.Context(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "/chat/completions",
		Body:     io.NopCloser(strings.NewReader(`{"model":"deepseek/deepseek-v4-1-flash-1017","messages":[{"role":"user","content":"hi"}]}`)),
	})
	require.NoError(t, err)
	defer resp.Body.Close()
	request := capture.Last(t)
	assert.Equal(t, "Bearer test-key", request.Header.Get("Authorization"))
	assert.Equal(t, "deepseek/deepseek-v4-1-flash-1017", request.JSON(t)["model"])
}

func TestEmbeddingsUnsupported(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{})
	_, err := provider.Embeddings(t.Context(), &core.EmbeddingRequest{Model: "any", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "straitly does not support embeddings")
}
