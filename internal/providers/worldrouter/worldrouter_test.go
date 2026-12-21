package worldrouter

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
		Type:           "worldrouter",
		DefaultBaseURL: "https://inference-api.worldrouter.ai/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsPreservesReportedModes(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"data":[
		{"id":"claude-sonnet-4-6:value-lite","object":"model","owned_by":"anthropic"},
		{"id":"gpt-image-2","object":"model","owned_by":"openai","metadata":{"modes":["image_generation"],"description":"Generates images"}}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	models, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, models.Data, 2)
	if models.Data[0].Metadata != nil {
		assert.Empty(t, models.Data[0].Metadata.Modes)
	}
	require.NotNil(t, models.Data[1].Metadata)
	assert.Equal(t, []string{"image_generation"}, models.Data[1].Metadata.Modes)
	assert.Equal(t, "Generates images", models.Data[1].Metadata.Description)
}

func TestPassthroughProjectAttribution(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	passthrough, ok := provider.(core.PassthroughProvider)
	require.True(t, ok)
	resp, err := passthrough.Passthrough(t.Context(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "/chat/completions",
		Headers:  http.Header{"OpenAI-Project": {"team/project"}},
		Body:     io.NopCloser(strings.NewReader(`{"model":"claude-sonnet-4-6:value-lite","messages":[{"role":"user","content":"hi"}]}`)),
	})
	require.NoError(t, err)
	defer resp.Body.Close()
	request := capture.Last(t)
	assert.Equal(t, "team/project", request.Header.Get("OpenAI-Project"))
	assert.Equal(t, "Bearer test-key", request.Header.Get("Authorization"))
	assert.Equal(t, "claude-sonnet-4-6:value-lite", request.JSON(t)["model"])
}
