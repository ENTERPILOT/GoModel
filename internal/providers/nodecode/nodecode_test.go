package nodecode

import (
	"io"
	"net/http"
	"net/http/httptest"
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
		{"id":"nodecode-cyber-v1","kind":"chat","name":"Cyber v1","owned_by":"nodecode","context_length":1048576,"max_output_tokens":131072,"pricing":{"input_per_million":0.33,"cached_input_per_million":0.009,"output_per_million":1.32,"currency":"usd"}},
		{"id":"nodecode-decide-v1","kind":"chat"},
		{"id":"nodecode-image-v1","kind":"image","context_length":null,"max_output_tokens":null},
		{"id":" ","kind":"chat"},
		{"id":"proxy-with-limits","object":"model","context_length":65536,"max_output_tokens":8192,"pricing":{"input_per_million":0.5}},
		{"id":"proxy-model","object":"model"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
	models, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, models.Data, 3)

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
	require.NotNil(t, cyber.Metadata.Pricing)
	assert.Equal(t, "USD", cyber.Metadata.Pricing.Currency)
	assert.Equal(t, new(0.33), cyber.Metadata.Pricing.InputPerMtok)
	assert.Equal(t, new(0.009), cyber.Metadata.Pricing.CachedInputPerMtok)
	assert.Equal(t, new(1.32), cyber.Metadata.Pricing.OutputPerMtok)

	proxyWithLimits := models.Data[1]
	assert.Equal(t, "proxy-with-limits", proxyWithLimits.ID)
	require.NotNil(t, proxyWithLimits.Metadata)
	assert.Empty(t, proxyWithLimits.Metadata.Modes)
	assert.Empty(t, proxyWithLimits.Metadata.Categories)
	assert.Equal(t, new(65536), proxyWithLimits.Metadata.ContextWindow)
	assert.Equal(t, new(8192), proxyWithLimits.Metadata.MaxOutputTokens)
	require.NotNil(t, proxyWithLimits.Metadata.Pricing)
	assert.Equal(t, "USD", proxyWithLimits.Metadata.Pricing.Currency)
	assert.Equal(t, new(0.5), proxyWithLimits.Metadata.Pricing.InputPerMtok)
	assert.Nil(t, proxyWithLimits.Metadata.Pricing.OutputPerMtok)

	assert.Equal(t, "proxy-model", models.Data[2].ID)
	assert.Nil(t, models.Data[2].Metadata)
}

func TestChatNormalizesCyberReasoning(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"model":"nodecode-cyber-v1",
		"choices":[
			{"index":0,"message":{"role":"assistant","reasoning":"example","content":"OK"},"finish_reason":"stop"},
			{"index":1,"message":{"role":"assistant","reasoning":"dup","reasoning_content":"canonical","content":"OK2"},"finish_reason":"stop"}
		]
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
	require.Len(t, resp.Choices, 2)

	first := resp.Choices[0].Message
	assert.Equal(t, "OK", first.Content)
	assert.Nil(t, first.ExtraFields.Lookup("reasoning"))
	assert.JSONEq(t, `"example"`, string(first.ExtraFields.Lookup("reasoning_content")))

	second := resp.Choices[1].Message
	assert.Nil(t, second.ExtraFields.Lookup("reasoning"))
	assert.JSONEq(t, `"canonical"`, string(second.ExtraFields.Lookup("reasoning_content")))
}

func TestStreamChatNormalizesCyberReasoning(t *testing.T) {
	sse := "" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning\":\"step 1\"}}]}\n" +
		"\n" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"dup\",\"reasoning_content\":\"kept\"}}]}\n" +
		"\n" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n" +
		"\n" +
		"data: [DONE]\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer server.Close()

	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL + "/v1"}, providers.ProviderOptions{})
	stream, err := provider.StreamChatCompletion(t.Context(), &core.ChatRequest{
		Model:    "nodecode-cyber-v1",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
		Stream:   true,
	})
	require.NoError(t, err)
	defer func() { _ = stream.Close() }()

	body, err := io.ReadAll(stream)
	require.NoError(t, err)
	got := string(body)

	assert.NotContains(t, got, `"reasoning":`)
	assert.Contains(t, got, `"reasoning_content":"step 1"`)
	assert.Contains(t, got, `"reasoning_content":"kept"`)
	assert.Contains(t, got, `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"done"}}]}`)
	assert.Contains(t, got, "data: [DONE]\n")
}
