package gmicloud

import (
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

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:   Registration,
		Type:           "gmicloud",
		DefaultBaseURL: "https://api.gmi-serving.com/v1",
		Embeddings:     true,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestListModelsMarksChatModels(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"openai/gpt-5.5","object":"model"},
		{"id":"laion/CLIP-ViT-B-32-laion2B-s34B-b79K","object":"model"},
		{"id":"example/text-embedding","object":"model"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	list, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, list.Data, 3)
	require.NotNil(t, list.Data[0].Metadata)
	assert.Equal(t, []string{"chat"}, list.Data[0].Metadata.Modes)
	assert.Equal(t, core.CategoriesForModes([]string{"chat"}), list.Data[0].Metadata.Categories)
	assert.Nil(t, list.Data[1].Metadata, "CLIP is an embedding model")
	assert.Nil(t, list.Data[2].Metadata)
}

func TestOpenAIGPTModelsSendMaxCompletionTokens(t *testing.T) {
	limit := 64
	chat := func(model string) *core.ChatRequest {
		return &core.ChatRequest{Model: model, Messages: []core.Message{{Role: "user", Content: "hi"}}, MaxTokens: &limit}
	}
	responses := func(model string) *core.ResponsesRequest {
		return &core.ResponsesRequest{Model: model, Input: "hi", MaxOutputTokens: &limit}
	}
	calls := []struct {
		name   string
		stream bool
		send   func(core.Provider, string) error
	}{
		{"chat", false, func(p core.Provider, model string) error {
			_, err := p.ChatCompletion(t.Context(), chat(model))
			return err
		}},
		{"chat stream", true, func(p core.Provider, model string) error {
			body, err := p.StreamChatCompletion(t.Context(), chat(model))
			if err != nil {
				return err
			}
			return body.Close()
		}},
		{"responses", false, func(p core.Provider, model string) error {
			_, err := p.Responses(t.Context(), responses(model))
			return err
		}},
		{"responses stream", true, func(p core.Provider, model string) error {
			body, err := p.StreamResponses(t.Context(), responses(model))
			if err != nil {
				return err
			}
			return body.Close()
		}},
	}
	models := []struct{ model, field, absent string }{
		{"openai/gpt-5.5", "max_completion_tokens", "max_tokens"},
		{"deepseek-ai/DeepSeek-V4-Flash", "max_tokens", "max_completion_tokens"},
	}
	for _, call := range calls {
		for _, model := range models {
			t.Run(call.name+" "+model.model, func(t *testing.T) {
				server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
				if call.stream {
					server, capture = providertest.SSEServer(t, providertest.ChatChunkSSE)
				}
				provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
				require.NoError(t, call.send(provider, model.model))
				body := capture.Last(t).JSON(t)
				assert.EqualValues(t, limit, body[model.field])
				assert.NotContains(t, body, model.absent)
			})
		}
	}
}

func TestExplicitMaxCompletionTokensWins(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	var req core.ChatRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"openai/gpt-5.5","messages":[{"role":"user","content":"hi"}],"max_tokens":64,"max_completion_tokens":32}`), &req))
	_, err := provider.ChatCompletion(t.Context(), &req)
	require.NoError(t, err)
	body := capture.Last(t).JSON(t)
	assert.EqualValues(t, 32, body["max_completion_tokens"])
	assert.NotContains(t, body, "max_tokens")
}
