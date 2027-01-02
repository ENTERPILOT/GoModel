package greenpt

import (
	"io"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/config"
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
		Type:           "greenpt",
		DefaultBaseURL: "https://api.greenpt.ai/v1",
		Embeddings:     true,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestDiscoveryRespectsCredentialsAndAllowlist(t *testing.T) {
	const (
		planKey   = "plan-key"
		creditKey = "credit-key"
	)

	planModelsJSON := `{"object":"list","data":[` +
		`{"id":"deepseek-v4.1-flash-1214","object":"model","created":0,"owned_by":"deepseek"},` +
		`{"id":"glm-5.3-flash","object":"model","created":0,"owned_by":"z.ai"},` +
		`{"id":"green-embedding","object":"model","created":0,"owned_by":"greenpt"},` +
		`{"id":"green-rerank","object":"model","created":0,"owned_by":"greenpt"}` +
		`]}`
	creditModelsJSON := `{"object":"list","data":[` +
		`{"id":"deepseek-v4.1-flash-1214","object":"model","created":0,"owned_by":"deepseek"},` +
		`{"id":"glm-5.4","object":"model","created":0,"owned_by":"z.ai"},` +
		`{"id":"green-embedding","object":"model","created":0,"owned_by":"greenpt"},` +
		`{"id":"green-rerank","object":"model","created":0,"owned_by":"greenpt"}` +
		`]}`

	server, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			switch r.Header.Get("Authorization") {
			case "Bearer " + planKey:
				_, _ = io.WriteString(w, planModelsJSON)
			case "Bearer " + creditKey:
				_, _ = io.WriteString(w, creditModelsJSON)
			default:
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			_, _ = io.WriteString(w, providertest.ChatCompletionJSON)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/embeddings":
			_, _ = io.WriteString(w, providertest.EmbeddingsJSON)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"not found"}}`)
		}
	})

	baseURL := server.URL + "/v1"

	t.Run("plan key discovers plan catalog without credit-only models", func(t *testing.T) {
		registry := providers.NewModelRegistry()
		provider := New(providers.ProviderConfig{APIKey: planKey, BaseURL: baseURL}, providers.ProviderOptions{HTTPClient: server.Client()})
		registry.RegisterProviderWithNameAndType(provider, "greenpt", "greenpt")
		require.NoError(t, registry.Initialize(t.Context()))

		assert.True(t, registry.Supports("greenpt/deepseek-v4.1-flash-1214"))
		assert.True(t, registry.Supports("greenpt/glm-5.3-flash"))
		assert.True(t, registry.Supports("greenpt/green-embedding"))
		assert.False(t, registry.Supports("greenpt/glm-5.4"))
	})

	t.Run("credit key discovers credit-only models", func(t *testing.T) {
		registry := providers.NewModelRegistry()
		provider := New(providers.ProviderConfig{APIKey: creditKey, BaseURL: baseURL}, providers.ProviderOptions{HTTPClient: server.Client()})
		registry.RegisterProviderWithNameAndType(provider, "greenpt", "greenpt")
		require.NoError(t, registry.Initialize(t.Context()))

		assert.True(t, registry.Supports("greenpt/deepseek-v4.1-flash-1214"))
		assert.True(t, registry.Supports("greenpt/glm-5.4"))
		assert.True(t, registry.Supports("greenpt/green-embedding"))
	})

	t.Run("allowlist filters non-chat models and routes chat and embeddings", func(t *testing.T) {
		registry := providers.NewModelRegistry()
		provider := New(providers.ProviderConfig{APIKey: creditKey, BaseURL: baseURL}, providers.ProviderOptions{HTTPClient: server.Client()})
		registry.RegisterProviderWithNameAndType(provider, "greenpt", "greenpt")
		registry.SetProviderConfiguredModels("greenpt", []string{"deepseek-v4.1-flash-1214", "green-embedding"})
		registry.SetProviderModelsMode("greenpt", config.ConfiguredProviderModelsModeAllowlist)
		require.NoError(t, registry.Initialize(t.Context()))

		assert.True(t, registry.Supports("greenpt/deepseek-v4.1-flash-1214"))
		assert.True(t, registry.Supports("greenpt/green-embedding"))
		assert.False(t, registry.Supports("greenpt/green-rerank"))
		assert.False(t, registry.Supports("greenpt/glm-5.4"))

		router, err := providers.NewRouter(registry)
		require.NoError(t, err)

		_, err = router.ChatCompletion(t.Context(), &core.ChatRequest{
			Model:    "greenpt/deepseek-v4.1-flash-1214",
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		chatReq := capture.Last(t)
		assert.Equal(t, http.MethodPost, chatReq.Method)
		assert.Equal(t, "/v1/chat/completions", chatReq.Path)
		assert.Equal(t, "Bearer "+creditKey, chatReq.Header.Get("Authorization"))
		assert.Equal(t, "deepseek-v4.1-flash-1214", chatReq.JSON(t)["model"])

		_, err = router.Embeddings(t.Context(), &core.EmbeddingRequest{
			Model: "greenpt/green-embedding",
			Input: "hello",
		})
		require.NoError(t, err)
		embReq := capture.Last(t)
		assert.Equal(t, http.MethodPost, embReq.Method)
		assert.Equal(t, "/v1/embeddings", embReq.Path)
		assert.Equal(t, "Bearer "+creditKey, embReq.Header.Get("Authorization"))
		assert.Equal(t, "green-embedding", embReq.JSON(t)["model"])
	})
}

func TestListModelsKeepsRoutableModelsAndMarksModes(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[`+
		`{"id":"deepseek-v4.1-flash-1214","object":"model","created":0,"owned_by":"deepseek"},`+
		`{"id":"qwen3-embedding-8b","object":"model","created":0,"owned_by":"greenpt"},`+
		`{"id":"bge-multilingual-gemma2","object":"model","created":0,"owned_by":"greenpt"},`+
		`{"id":"green-rerank","object":"model","created":0,"owned_by":"greenpt"},`+
		`{"id":"green-s","object":"model","created":0,"owned_by":"greenpt"},`+
		`{"id":"green-s-pro","object":"model","created":0,"owned_by":"greenpt"},`+
		`{"id":"metis","object":"model","created":0,"owned_by":"greenpt"}`+
		`]}`)
	provider := New(providers.ProviderConfig{APIKey: "key", BaseURL: server.URL + "/v1"}, providers.ProviderOptions{HTTPClient: server.Client()})

	list, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	modes := map[string][]string{}
	for _, model := range list.Data {
		require.NotNil(t, model.Metadata, model.ID)
		modes[model.ID] = model.Metadata.Modes
	}
	assert.Equal(t, map[string][]string{
		"deepseek-v4.1-flash-1214": {"chat"},
		"qwen3-embedding-8b":       {"embedding"},
		"bge-multilingual-gemma2":  {"embedding"},
	}, modes)
}

func TestDiscoveredRerankModelIsNotChatRoutable(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[`+
		`{"id":"deepseek-v4.1-flash-1214","object":"model","created":0,"owned_by":"deepseek"},`+
		`{"id":"green-rerank","object":"model","created":0,"owned_by":"greenpt"}`+
		`]}`)
	registry := providers.NewModelRegistry()
	provider := New(providers.ProviderConfig{APIKey: "key", BaseURL: server.URL + "/v1"}, providers.ProviderOptions{HTTPClient: server.Client()})
	registry.RegisterProviderWithNameAndType(provider, "greenpt", "greenpt")
	require.NoError(t, registry.Initialize(t.Context()))

	assert.True(t, registry.Supports("greenpt/deepseek-v4.1-flash-1214"))
	assert.False(t, registry.Supports("greenpt/green-rerank"))
}
