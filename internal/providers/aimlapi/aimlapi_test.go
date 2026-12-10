package aimlapi

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/models", r.URL.Path)
		assert.Equal(t, "Bearer aiml-test-key", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"openai/gpt-4o-mini","type":"openai/chat-completions","info":{"name":"GPT-4o Mini","developer":"Open AI","contextLength":128000,"outputMax":16384}},
			{"id":"text-embedding-3-small","type":"openai/embeddings","info":{"name":"Embedding 3 Small"}},
			{"id":"google/gemini-nano-banana-3","type":"openai/image-generations"},
			{"id":"alibaba/happy-wan","type":"internal/video-generations/submit"},
			{"id":"claude-sonnet","type":"anthropic/messages"}
		]}`))
	}))
	defer server.Close()

	provider := newTestProvider("aiml-test-key", server.URL, server.Client(), llmclient.Hooks{})
	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)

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
	foreignAuth := make(chan string, 1)
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignAuth <- r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer foreign.Close()
	// Serve the foreign side under "localhost" so it is a different host
	// from the 127.0.0.1 origin below.
	foreignURL := "http://localhost:" + foreign.Listener.Addr().(*net.TCPAddr).AddrPort().String()[len("127.0.0.1:"):]

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer aiml-test-key", r.Header.Get("Authorization"))
		http.Redirect(w, r, foreignURL+"/models", http.StatusFound)
	}))
	defer origin.Close()

	provider := newTestProvider("aiml-test-key", origin.URL, &http.Client{}, llmclient.Hooks{})
	_, _ = provider.ListModels(context.Background())
	select {
	case got := <-foreignAuth:
		assert.Empty(t, got, "API key leaked to the redirect target")
	default:
	}
}

func newTestProvider(apiKey, baseURL string, httpClient *http.Client, hooks llmclient.Hooks) *Provider {
	opts := providertest.Options(hooks)
	opts.HTTPClient = httpClient
	return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts).(*Provider)
}
