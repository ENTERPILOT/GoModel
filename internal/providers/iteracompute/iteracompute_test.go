package iteracompute

import (
	"context"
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
		Type:           "iteracompute",
		DefaultBaseURL: "https://api.iteracompute.com/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	providertest.AssertNoNativeSurfaces(t, New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{}))
}

func TestChatCompletion_PreservesVendorPrefixedModelAndTools(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"chatcmpl-ic",
		"created":1765843200,
		"model":"deepseek/deepseek-v4.1-flash",
		"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}
	}`)

	provider := New(providers.ProviderConfig{APIKey: "ic-key", BaseURL: server.URL}, providers.ProviderOptions{})
	resp, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "deepseek/deepseek-v4.1-flash",
		Messages: []core.Message{{Role: "user", Content: "Use the tool"}},
		Tools: []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name":       "lookup",
				"parameters": map[string]any{"type": "object"},
			},
		}},
		ToolChoice: "auto",
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.Equal(t, "deepseek/deepseek-v4.1-flash", sent["model"])
	assert.Equal(t, "auto", sent["tool_choice"])
	assert.Len(t, sent["tools"], 1)
	require.Len(t, resp.Choices, 1)
	assert.Len(t, resp.Choices[0].Message.ToolCalls, 1)
}

func TestPassthroughKeepsModelIDAndBearerAuth(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := New(providers.ProviderConfig{APIKey: "ic-key", BaseURL: server.URL}, providers.ProviderOptions{})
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
	assert.Equal(t, "Bearer ic-key", request.Header.Get("Authorization"))
	assert.Equal(t, "z-ai/glm-5.3", request.JSON(t)["model"])
}
