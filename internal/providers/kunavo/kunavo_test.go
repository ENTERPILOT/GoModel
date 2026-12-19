package kunavo

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:    Registration,
		Type:            "kunavo",
		DefaultBaseURL:  "https://api.kunavo.com/v1",
		NativeResponses: true,
		Embeddings:      true,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
	provider := New(providers.ProviderConfig{APIKey: "test-key"}, providers.ProviderOptions{})
	providertest.AssertNoNativeSurfaces(t, provider)
	_, lifecycle := provider.(core.NativeResponseLifecycleProvider)
	assert.False(t, lifecycle)
}

func TestResponsesBackground(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields string
		reject bool
	}{
		{"background", `"background":true`, true},
		{"first", `"background":true,"background":false`, true},
		{"last", `"background":false,"background":true`, true},
		{"foreground", `"background":false`, false},
		{"nonboolean", `"background":"true"`, true},
		{"absent", `"custom_field":true`, false},
		{"null", `"background":null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{"id":"resp_test","status":"completed"}`)
			provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providers.ProviderOptions{})
			var req core.ResponsesRequest
			require.NoError(t, json.Unmarshal([]byte(`{"model":"test","input":"hi",`+tc.fields+`}`), &req))
			_, err := provider.Responses(t.Context(), &req)
			stream, streamErr := provider.StreamResponses(t.Context(), &req)
			if stream != nil {
				defer stream.Close()
			}
			if tc.reject {
				assert.Zero(t, capture.Count())
				for _, got := range []error{err, streamErr} {
					var invalid *core.GatewayError
					require.ErrorAs(t, got, &invalid)
					assert.Equal(t, http.StatusBadRequest, invalid.StatusCode)
					assert.Contains(t, invalid.Message, "background")
				}
				return
			}
			require.NoError(t, err)
			require.NoError(t, streamErr)
			assert.Equal(t, 2, capture.Count())
		})
	}
}

func TestListModelsUsesKunavoEndpoint(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"claude-sonnet-4-6","name":"Claude Sonnet 4.6","owned_by":"anthropic","created":1771286400,
		 "context_length":1000000,"kunavo":{"endpoint":"chat","max_output_tokens":128000,
		 "capabilities":["vision","function","streaming"]}},
		{"id":"image","kunavo":{"endpoint":"image"}},
		{"id":"edit","kunavo":{"endpoint":"image_edit"}},
		{"id":"video","kunavo":{"endpoint":"video"}},
		{"id":"music","kunavo":{"endpoint":"audio_music"}},
		{"id":"unknown","kunavo":{"endpoint":"future"}},
		{"id":" ","kunavo":{"endpoint":"chat"}},
		{"id":"embed-test","kunavo":{"endpoint":"embedding","context_window":null,"max_output_tokens":null}},
		{"id":"chat-test","kunavo":{"endpoint":"chat","context_window":8192}},
		{"id":"plain"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL + "/v1"}, providers.ProviderOptions{})
	list, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	sent := capture.Last(t)
	assert.Equal(t, "/v1/models", sent.Path)
	assert.Equal(t, "Bearer test-key", sent.Header.Get("Authorization"))

	require.Len(t, list.Data, 4)
	chat := list.Data[0]
	assert.Equal(t, "claude-sonnet-4-6", chat.ID)
	assert.Equal(t, "anthropic", chat.OwnedBy)
	assert.Equal(t, int64(1771286400), chat.Created)
	require.NotNil(t, chat.Metadata)
	assert.Equal(t, "Claude Sonnet 4.6", chat.Metadata.DisplayName)
	assert.Equal(t, []string{"chat", "responses"}, chat.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, chat.Metadata.Categories)
	assert.Equal(t, new(1000000), chat.Metadata.ContextWindow)
	assert.Equal(t, new(128000), chat.Metadata.MaxOutputTokens)
	assert.Equal(t, map[string]bool{"vision": true, "function_calling": true, "streaming": true}, chat.Metadata.Capabilities)

	embedding := list.Data[1]
	assert.Equal(t, "embed-test", embedding.ID)
	assert.Equal(t, "kunavo", embedding.OwnedBy)
	require.NotNil(t, embedding.Metadata)
	assert.Equal(t, []string{"embedding"}, embedding.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryEmbedding}, embedding.Metadata.Categories)
	assert.Nil(t, embedding.Metadata.ContextWindow)
	assert.Nil(t, embedding.Metadata.MaxOutputTokens)

	require.NotNil(t, list.Data[2].Metadata)
	assert.Equal(t, new(8192), list.Data[2].Metadata.ContextWindow)
	assert.Equal(t, "plain", list.Data[3].ID)
	require.NotNil(t, list.Data[3].Metadata)
	assert.Empty(t, list.Data[3].Metadata.Modes)
}

func TestMessagesPassthrough(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"type":"message","role":"assistant","content":[]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL + "/v1"}, providers.ProviderOptions{})
	passthrough, ok := provider.(core.PassthroughProvider)
	require.True(t, ok)
	const body = `{"model":"claude-sonnet-4-6","max_tokens":16,"messages":[{"role":"user","content":"Hi"}]}`
	resp, err := passthrough.Passthrough(t.Context(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "/messages",
		Headers:  http.Header{"Anthropic-Version": {"2023-06-01"}, "Content-Type": {"application/json"}},
		Body:     io.NopCloser(strings.NewReader(body)),
	})
	require.NoError(t, err)
	defer resp.Body.Close()
	sent := capture.Last(t)
	assert.Equal(t, "/v1/messages", sent.Path)
	assert.Equal(t, "Bearer test-key", sent.Header.Get("Authorization"))
	assert.Equal(t, "2023-06-01", sent.Header.Get("Anthropic-Version"))
	assert.Equal(t, body, string(sent.Body))
}
