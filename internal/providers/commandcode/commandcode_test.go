package commandcode

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestProvider builds a provider whose OpenAI-compatible and Anthropic
// /messages paths both point at the same test server.
func newTestProvider(serverURL string, client *http.Client) *Provider {
	return newHTTPTestProvider("sk-commandcode", serverURL, client, llmclient.Hooks{})
}

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:   Registration,
		Type:           "commandcode",
		DefaultBaseURL: "https://api.commandcode.ai/provider/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
		Embeddings: false,
	})
	providertest.AssertNoNativeSurfaces(t, newTestProvider("", nil))
}

func TestChatCompletion_AnthropicStyleModel_UsesMessages(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"msg_commandcode",
		"model":"claude-sonnet-5-5",
		"content":[{"type":"text","text":"hello"}],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":5,"output_tokens":2}
	}`)

	resp, err := newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)

	req := capture.Last(t)
	assert.Equal(t, "/messages", req.Path)
	assert.Equal(t, "sk-commandcode", req.Header.Get("x-api-key"))
	assert.Empty(t, req.Header.Get("Authorization"))
	assert.NotEmpty(t, req.Header.Get("anthropic-version"))
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "hello", resp.Choices[0].Message.Content)
}

func TestStreamChatCompletion_RoutesByModel(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		wantPath string
	}{
		{"openai-style", "z-ai/glm-5.3-flash", "/chat/completions"},
		{"anthropic-style", "claude-sonnet-5-5", "/messages"},
		{"anthropic-style other generation", "claude-opus-4-8", "/messages"},
		{"anthropic-style fable", "claude-fable-5", "/messages"},
		{"prefixed anthropic-style", "commandcode/claude-sonnet-5-5", "/messages"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := providertest.SSEServer(t, "data: [DONE]\n\n")
			stream, err := newTestProvider(server.URL, server.Client()).StreamChatCompletion(context.Background(), &core.ChatRequest{
				Model:    tt.model,
				Messages: []core.Message{{Role: "user", Content: "hi"}},
			})
			require.NoError(t, err)

			_, _ = io.Copy(io.Discard, stream)
			_ = stream.Close()
			assert.Equal(t, tt.wantPath, capture.Last(t).Path)
		})
	}
}

// TestMessagesModels_EmptyOverrideKeepsPrefixRule proves a malformed
// override (only empty entries) cannot silently disable Claude routing:
// the parsed set is empty, so the prefix rule stays in force.
func TestMessagesModels_EmptyOverrideKeepsPrefixRule(t *testing.T) {
	for _, value := range []string{",", " , , "} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(messagesModelsEnvVar, value)
			p := newTestProvider("", nil)
			assert.True(t, p.usesMessages("claude-sonnet-5-5"), "empty override must not disable the prefix rule")
			assert.False(t, p.usesMessages("z-ai/glm-5.3-flash"))
		})
	}
}

func TestMessagesModels_EnvOverride(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "foo-model, bar-model, z-ai/glm-5.3-flash")
	p := newTestProvider("", nil)

	assert.True(t, p.usesMessages("foo-model"))
	assert.True(t, p.usesMessages("bar-model"))
	// The explicit list replaces the prefix rule entirely.
	assert.False(t, p.usesMessages("claude-sonnet-5-5"))
	assert.True(t, p.usesMessages("commandcode/foo-model"))
	// A namespaced override entry matches the full requested ID.
	assert.True(t, p.usesMessages("z-ai/glm-5.3-flash"))
}

// TestUsesMessages_DefaultPrefixRule proves the general rule: every
// claude-* model routes to /messages (the docs' split), regardless of
// generation, while open models stay on /chat/completions — including the
// three open models Command Code also serves on /messages.
func TestUsesMessages_DefaultPrefixRule(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "")
	p := newTestProvider("", nil)

	for _, model := range []string{
		"claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-4-8",
		"claude-fable-5", "claude-haiku-4-5-20251001",
		"commandcode/claude-sonnet-4-6",
	} {
		assert.True(t, p.usesMessages(model), model)
	}
	for _, model := range []string{
		"z-ai/glm-5.3-flash", "deepseek/deepseek-v4.1-flash",
		"moonshotai/Kimi-K3", "meta/muse-ember-1.1", "gpt-5.5",
	} {
		assert.False(t, p.usesMessages(model), model)
	}
}
