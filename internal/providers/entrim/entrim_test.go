package entrim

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

func newTestProvider(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) *Provider {
	opts := providertest.Options(hooks)
	opts.HTTPClient = client
	return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts).(*Provider)
}

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:   Registration,
		Type:           "entrim",
		DefaultBaseURL: "https://api.entrim.ai/v1",
		Embeddings:     true,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			return newTestProvider(apiKey, baseURL, client, hooks)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "entrim-key"}, providertest.Options(llmclient.Hooks{})))
}

func TestUnsupportedOptionalSurfaces(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "entrim-key"}, providers.ProviderOptions{})
	_, ok := any(provider).(core.ImageProvider)
	assert.False(t, ok, "provider should not implement core.ImageProvider")
	_, ok = any(provider).(core.ImageEditProvider)
	assert.False(t, ok, "provider should not implement core.ImageEditProvider")
	_, ok = any(provider).(core.ModerationProvider)
	assert.False(t, ok, "provider should not implement core.ModerationProvider")
	_, ok = any(provider).(core.AudioTranslationProvider)
	assert.False(t, ok, "provider should not implement core.AudioTranslationProvider")
}

func TestChatCompletion_MapsReasoningToReasoningEffort(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newTestProvider("entrim-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:     "zai-org/GLM-5.3-Flash",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: " MAX "},
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.NotContains(t, sent, "reasoning")
	assert.Equal(t, "high", sent["reasoning_effort"])
}

func TestChatCompletion_PreservesNoneReasoningEffort(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newTestProvider("entrim-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:     "deepseek-ai/DeepSeek-V4.1-Flash-1214",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: "none"},
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.NotContains(t, sent, "reasoning")
	assert.Equal(t, "none", sent["reasoning_effort"])
}

func TestChatCompletion_DropsEmptyReasoning(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newTestProvider("entrim-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:     "zai-org/GLM-5.3-Flash",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: " "},
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.NotContains(t, sent, "reasoning")
	assert.NotContains(t, sent, "reasoning_effort")
}

func TestResponses_MapsReasoningThroughChatTranslation(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newTestProvider("entrim-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.Responses(t.Context(), &core.ResponsesRequest{
		Model:     "zai-org/GLM-5.3-Flash",
		Input:     "hi",
		Reasoning: &core.Reasoning{Effort: "minimal"},
	})
	require.NoError(t, err)

	req := capture.Last(t)
	assert.Equal(t, "/chat/completions", req.Path)
	sent := req.JSON(t)
	assert.NotContains(t, sent, "reasoning")
	assert.Equal(t, "low", sent["reasoning_effort"])
}

func TestChatCompletion_NormalizesFlatReasoningEffort(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newTestProvider("entrim-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:    "zai-org/GLM-5.3-Flash",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"reasoning_effort": json.RawMessage(`"xhigh"`),
			"x_trace":          json.RawMessage(`"keep"`),
		}),
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.Equal(t, "high", sent["reasoning_effort"])
	assert.Equal(t, "keep", sent["x_trace"])
}

func TestNormalizeReasoningEffort(t *testing.T) {
	tests := []struct {
		effort string
		want   string
	}{
		{"low", "low"},
		{" MEDIUM ", "medium"},
		{"high", "high"},
		{"minimal", "low"},
		{"none", "none"},
		{"xhigh", "high"},
		{"max", "high"},
		{"unknown", "unknown"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, normalizeReasoningEffort(tt.effort), "normalizeReasoningEffort(%q)", tt.effort)
	}
}

func TestAdaptChatRequest_DoesNotMutateCallerRequest(t *testing.T) {
	reasoning := &core.Reasoning{Effort: "medium"}
	reasoningSnapshot := *reasoning
	extra := core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
		"x_trace": json.RawMessage(`"keep"`),
	})
	extraSnapshot := core.CloneUnknownJSONFields(extra)
	req := &core.ChatRequest{
		Model:       "zai-org/GLM-5.3-Flash",
		Reasoning:   reasoning,
		ExtraFields: extra,
	}

	adapted, err := adaptChatRequest(req)
	require.NoError(t, err)
	require.NotNil(t, adapted)
	assert.Nil(t, adapted.Reasoning)
	assert.Equal(t, `"medium"`, string(adapted.ExtraFields.Lookup("reasoning_effort")))
	assert.Equal(t, `"keep"`, string(adapted.ExtraFields.Lookup("x_trace")))

	require.Same(t, reasoning, req.Reasoning)
	assert.Equal(t, reasoningSnapshot, *req.Reasoning)
	assert.Equal(t, extraSnapshot, req.ExtraFields)
	assert.Equal(t, `"keep"`, string(req.ExtraFields.Lookup("x_trace")))
}

func TestAdaptChatRequest_NilRequest(t *testing.T) {
	adapted, err := adaptChatRequest(nil)
	require.NoError(t, err)
	assert.Nil(t, adapted)
}
