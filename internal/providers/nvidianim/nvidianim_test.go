package nvidianim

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

func TestChatCompletion_MapsReasoningToReasoningEffort(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := New(providers.ProviderConfig{APIKey: "nvapi-test", BaseURL: server.URL}, providers.ProviderOptions{})

	_, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:     "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: "medium"},
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.NotContains(t, sent, "reasoning")
	assert.Equal(t, "medium", sent["reasoning_effort"])
}

func TestChatCompletion_DropsEmptyReasoning(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := New(providers.ProviderConfig{APIKey: "nvapi-test", BaseURL: server.URL}, providers.ProviderOptions{})

	_, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:     "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: " "},
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.NotContains(t, sent, "reasoning")
	assert.NotContains(t, sent, "reasoning_effort")
}

func TestResponses_MapsReasoningAndDropsClientMetadata(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := New(providers.ProviderConfig{APIKey: "nvapi-test", BaseURL: server.URL}, providers.ProviderOptions{})

	req := &core.ResponsesRequest{
		Model:     "nvidia/nemotron-3.5-lightning-30b-a3b",
		Input:     "hi",
		Reasoning: &core.Reasoning{Effort: "high"},
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"client_metadata": json.RawMessage(`{"trace":"secret"}`),
			"x_trace":         json.RawMessage(`"keep"`),
		}),
	}
	_, err := provider.Responses(t.Context(), req)
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.Equal(t, "/chat/completions", capture.Last(t).Path)
	assert.NotContains(t, sent, "reasoning")
	assert.Equal(t, "high", sent["reasoning_effort"])
	assert.Nil(t, sent["client_metadata"])
	assert.Equal(t, "keep", sent["x_trace"])
}

func TestAdaptChatRequest_DoesNotMutateCallerRequest(t *testing.T) {
	reasoning := &core.Reasoning{Effort: "high"}
	extra := core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
		"client_metadata": json.RawMessage(`{"trace":"secret"}`),
		"x_trace":         json.RawMessage(`"keep"`),
	})
	req := &core.ChatRequest{
		Model:       "nvidia/nemotron-3.5-lightning-30b-a3b",
		Reasoning:   reasoning,
		ExtraFields: extra,
	}

	adapted, err := adaptChatRequest(req)
	require.NoError(t, err)
	require.NotNil(t, adapted)
	assert.Nil(t, adapted.Reasoning)
	assert.Equal(t, `"high"`, string(adapted.ExtraFields.Lookup("reasoning_effort")))
	assert.Nil(t, adapted.ExtraFields.Lookup("client_metadata"))
	assert.Equal(t, `"keep"`, string(adapted.ExtraFields.Lookup("x_trace")))

	require.Same(t, reasoning, req.Reasoning)
	require.Equal(t, extra, req.ExtraFields)
}

func TestAdaptChatRequest_NilRequest(t *testing.T) {
	adapted, err := adaptChatRequest(nil)
	require.NoError(t, err)
	assert.Nil(t, adapted)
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
