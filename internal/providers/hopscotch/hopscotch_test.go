package hopscotch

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
		Type:           "hopscotch",
		DefaultBaseURL: "https://api.hopscotchlabs.ai/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsKeepsChatModels(t *testing.T) {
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
	ids := make([]string, 0, len(models.Data))
	for _, model := range models.Data {
		ids = append(ids, model.ID)
		require.NotNil(t, model.Metadata)
		assert.Equal(t, []string{"chat"}, model.Metadata.Modes)
		assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, model.Metadata.Categories)
	}
	assert.Equal(t, []string{"z-ai/glm-5.3", "openai-main/gpt-5.5", "org/unlabeled"}, ids)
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
