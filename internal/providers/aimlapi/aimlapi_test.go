package aimlapi

import (
	"context"
	"net"
	"net/http"
	"strconv"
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
		Type:           "aimlapi",
		DefaultBaseURL: "https://api.aimlapi.com/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			return newTestProvider(apiKey, baseURL, client, hooks)
		},
		Embeddings: true,
	})

	provider := New(providers.ProviderConfig{APIKey: "aiml-test-key"}, providers.ProviderOptions{})
	providertest.AssertNoNativeSurfaces(t, provider)
}

func TestListModelsKeepsChatAndEmbeddingEntries(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"openai/gpt-4o-mini","type":"openai/chat-completions","info":{"name":"GPT-4o Mini","developer":"Open AI","contextLength":128000,"outputMax":16384}},
		{"id":"text-embedding-3-small","type":"openai/embeddings","info":{"name":"Embedding 3 Small"}},
		{"id":"google/gemini-nano-banana-3","type":"openai/image-generations"},
		{"id":"alibaba/happy-wan","type":"internal/video-generations/submit"},
		{"id":"claude-sonnet","type":"anthropic/messages"}
	]}`)

	provider := newTestProvider("aiml-test-key", server.URL, server.Client(), llmclient.Hooks{})
	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)
	sent := capture.Last(t)
	assert.Equal(t, "/models", sent.Path)
	assert.Equal(t, "Bearer aiml-test-key", sent.Header.Get("Authorization"))

	byID := map[string]core.Model{}
	for _, model := range resp.Data {
		byID[model.ID] = model
	}
	require.Len(t, byID, 2)

	chat := byID["openai/gpt-4o-mini"]
	require.NotNil(t, chat.Metadata)
	assert.Equal(t, []string{"chat", "responses"}, chat.Metadata.Modes)
	assert.Equal(t, "GPT-4o Mini", chat.Metadata.DisplayName)
	assert.Equal(t, "Open AI", chat.OwnedBy)
	require.NotNil(t, chat.Metadata.ContextWindow)
	assert.Equal(t, 128000, *chat.Metadata.ContextWindow)
	require.NotNil(t, chat.Metadata.MaxOutputTokens)
	assert.Equal(t, 16384, *chat.Metadata.MaxOutputTokens)

	embedding := byID["text-embedding-3-small"]
	require.NotNil(t, embedding.Metadata)
	assert.Equal(t, []string{"embedding"}, embedding.Metadata.Modes)
	assert.Equal(t, "aimlapi", embedding.OwnedBy)
}

// A redirect from the AI/ML API host to another host must not carry the key.
func TestRedirectToAnotherHostDropsAPIKey(t *testing.T) {
	foreign, foreignCapture := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[]}`)
	// Serve the foreign side under "localhost" so it is a different host
	// from the 127.0.0.1 origin below.
	foreignURL := "http://localhost:" + strconv.Itoa(foreign.Listener.Addr().(*net.TCPAddr).Port)

	origin, originCapture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, foreignURL+"/models", http.StatusFound)
	})

	provider := newTestProvider("aiml-test-key", origin.URL, &http.Client{}, llmclient.Hooks{})
	_, err := provider.ListModels(context.Background())
	require.NoError(t, err, "redirect must be followed to the foreign host")

	assert.Equal(t, "Bearer aiml-test-key", originCapture.Last(t).Header.Get("Authorization"))
	require.Equal(t, 1, foreignCapture.Count(), "redirect target was not reached")
	assert.Empty(t, foreignCapture.Last(t).Header.Get("Authorization"), "API key leaked to the redirect target")
}

func newTestProvider(apiKey, baseURL string, httpClient *http.Client, hooks llmclient.Hooks) *Provider {
	opts := providertest.Options(hooks)
	opts.HTTPClient = httpClient
	return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts).(*Provider)
}
