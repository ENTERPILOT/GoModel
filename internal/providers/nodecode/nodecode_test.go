package nodecode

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
		Registration:    Registration,
		Type:            "nodecode",
		DefaultBaseURL:  "https://api.nodecode.ai/v1",
		NativeResponses: true,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsFiltersNonGenerativeEntries(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"nodecode-cyber-v1","kind":"chat","name":"Cyber v1","owned_by":"nodecode","context_length":1048576,"max_output_tokens":131072},
		{"id":"nodecode-decide-v1","kind":"chat"},
		{"id":"nodecode-image-v1","kind":"image","context_length":null,"max_output_tokens":null},
		{"id":" ","kind":"chat"},
		{"id":"proxy-model","object":"model"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	models, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, models.Data, 2)
	cyber := models.Data[0]
	assert.Equal(t, "nodecode-cyber-v1", cyber.ID)
	assert.Equal(t, "nodecode", cyber.OwnedBy)
	assert.Equal(t, "model", cyber.Object)
	require.NotNil(t, cyber.Metadata)
	assert.Equal(t, "Cyber v1", cyber.Metadata.DisplayName)
	assert.Equal(t, []string{"chat", "responses"}, cyber.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, cyber.Metadata.Categories)
	assert.Equal(t, new(1048576), cyber.Metadata.ContextWindow)
	assert.Equal(t, new(131072), cyber.Metadata.MaxOutputTokens)
	assert.Equal(t, "proxy-model", models.Data[1].ID)
	assert.Nil(t, models.Data[1].Metadata)
}

func TestChatPreservesCyberReasoning(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"model":"nodecode-cyber-v1",
		"choices":[{"index":0,"message":{"role":"assistant","reasoning":"example","content":"OK"},"finish_reason":"stop"}]
	}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL + "/v1"}, providers.ProviderOptions{})
	resp, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:    "nodecode-cyber-v1",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)
	sent := capture.Last(t)
	assert.Equal(t, "/v1/chat/completions", sent.Path)
	assert.Equal(t, "nodecode-cyber-v1", sent.JSON(t)["model"])
	require.Len(t, resp.Choices, 1)
	message := resp.Choices[0].Message
	assert.Equal(t, "OK", message.Content)
	assert.JSONEq(t, `"example"`, string(message.ExtraFields.Lookup("reasoning")))
}
