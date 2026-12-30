package commandcode

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goccy/go-json"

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

func TestSetBaseURLUpdatesBothDialectClients(t *testing.T) {
	server, capture := headerServer(t)
	p := newTestProvider("http://initial.invalid/v1", server.Client())
	p.SetBaseURL(server.URL)

	for _, model := range []string{"z-ai/glm-5.3-flash", "claude-sonnet-5-5"} {
		_, err := p.ChatCompletion(context.Background(), chatRequest(model))
		require.NoError(t, err)
	}

	requests := capture.All()
	require.Len(t, requests, 2)
	assert.Equal(t, "/chat/completions", requests[0].Path)
	assert.Equal(t, "/messages", requests[1].Path)
}

func TestStreamChatCompletion_RoutesByModel(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		wantPath  string
		wantModel string
	}{
		{"openai-style", "z-ai/glm-5.3-flash", "/chat/completions", "z-ai/glm-5.3-flash"},
		{"anthropic-style", "claude-sonnet-5-5", "/messages", "claude-sonnet-5-5"},
		{"anthropic-style other generation", "claude-opus-4-8", "/messages", "claude-opus-4-8"},
		{"anthropic-style fable", "claude-fable-5", "/messages", "claude-fable-5"},
		{"prefixed anthropic-style", "commandcode/claude-sonnet-5-5", "/messages", "claude-sonnet-5-5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := providertest.SSEServer(t, "data: [DONE]\n\n")
			req := &core.ChatRequest{
				Model:    tt.model,
				Messages: []core.Message{{Role: "user", Content: "hi"}},
			}
			stream, err := newTestProvider(server.URL, server.Client()).StreamChatCompletion(context.Background(), req)
			require.NoError(t, err)

			_, _ = io.Copy(io.Discard, stream)
			_ = stream.Close()
			sent := capture.Last(t)
			assert.Equal(t, tt.wantPath, sent.Path)
			assert.Equal(t, tt.wantModel, sent.JSON(t)["model"])
			assert.Equal(t, tt.model, req.Model)
		})
	}
}

func TestMessagesRoutePreservesVendorModelID(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "z-ai/glm-5.3-flash")
	for _, tt := range []struct {
		name   string
		model  string
		stream bool
	}{
		{name: "chat", model: "z-ai/glm-5.3-flash"},
		{name: "prefixed chat", model: "commandcode/z-ai/glm-5.3-flash"},
		{name: "stream", model: "z-ai/glm-5.3-flash", stream: true},
		{name: "prefixed stream", model: "commandcode/z-ai/glm-5.3-flash", stream: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var serverURL string
			var client *http.Client
			var capture *providertest.Capture
			if tt.stream {
				server, captured := providertest.SSEServer(t,
					"event: message_start\n"+
						"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"z-ai/glm-5.3-flash\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"+
						"event: message_stop\n"+
						"data: {\"type\":\"message_stop\"}\n\n",
				)
				serverURL, client, capture = server.URL, server.Client(), captured
			} else {
				server, captured := providertest.JSONServer(t, http.StatusOK, `{"id":"msg_1","model":"z-ai/glm-5.3-flash","content":[],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
				serverURL, client, capture = server.URL, server.Client(), captured
			}
			req := &core.ChatRequest{
				Model:     tt.model,
				Messages:  []core.Message{{Role: "user", Content: "hi"}},
				Reasoning: &core.Reasoning{Effort: "off"},
			}
			original, err := json.Marshal(req)
			require.NoError(t, err)
			p := newTestProvider(serverURL, client)
			if tt.stream {
				stream, err := p.StreamChatCompletion(context.Background(), req)
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, stream)
				require.NoError(t, err)
				require.NoError(t, stream.Close())
			} else {
				_, err := p.ChatCompletion(context.Background(), req)
				require.NoError(t, err)
			}

			sent := capture.Last(t)
			assert.Equal(t, "/messages", sent.Path)
			assert.Equal(t, "z-ai/glm-5.3-flash", sent.JSON(t)["model"])
			after, err := json.Marshal(req)
			require.NoError(t, err)
			assert.JSONEq(t, string(original), string(after))
		})
	}
}

func TestStreamChatCompletion_MessagesUsesCommandCodeProviderName(t *testing.T) {
	server, _ := providertest.SSEServer(t,
		"event: message_start\n"+
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"+
			"event: message_stop\n"+
			"data: {\"type\":\"message_stop\"}\n\n",
	)

	stream, err := newTestProvider(server.URL, server.Client()).StreamChatCompletion(context.Background(), chatRequest("claude-sonnet-5-5"))
	require.NoError(t, err)
	out, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	assert.Contains(t, string(out), `"provider":"commandcode"`)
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
	assert.False(t, p.usesMessages("claude-sonnet-5-5"))
	assert.True(t, p.usesMessages("commandcode/foo-model"))
	assert.True(t, p.usesMessages("z-ai/glm-5.3-flash"))
	assert.True(t, p.usesMessages("commandcode/z-ai/glm-5.3-flash"))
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

// The messages route keeps an explicit effort within the policy ceiling.
func TestChatCompletion_MessagesRouteAppliesEffortCeiling(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"msg_commandcode","type":"message","role":"assistant","model":"claude-sonnet-5-5",
		"content":[{"type":"text","text":"hello"}],
		"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "low"})

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, &core.ChatRequest{
		Model:     "claude-sonnet-5-5",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: "max"},
	})
	require.NoError(t, err)

	body := capture.Last(t).JSON(t)
	thinking, ok := body["thinking"].(map[string]any)
	require.True(t, ok, "expected a thinking block, body: %v", body)
	assert.Equal(t, "adaptive", thinking["type"])
	outputConfig, ok := body["output_config"].(map[string]any)
	require.True(t, ok, "expected output_config, body: %v", body)
	assert.Equal(t, "low", outputConfig["effort"])
}

func TestChatCompletion_MessagesRouteDoesNotInjectDefaultEffort(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"msg_commandcode","type":"message","role":"assistant","model":"claude-sonnet-5-5",
		"content":[{"type":"text","text":"hello"}],
		"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "low"})

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("claude-sonnet-5-5"))
	require.NoError(t, err)

	body := capture.Last(t).JSON(t)
	assert.NotContains(t, body, "thinking")
	assert.NotContains(t, body, "output_config")
}

// Under a "none" ceiling, messages-route models that can stop thinking
// keep none; AlwaysThinks models floor to "low".
func TestChatCompletion_MessagesRouteNoneCeilingKeepsNone(t *testing.T) {
	for _, tt := range []struct {
		name      string
		model     string
		reasoning *core.Reasoning
		flat      string
	}{
		{name: "sonnet nested max", model: "claude-sonnet-5-5", reasoning: &core.Reasoning{Effort: "max"}},
		{name: "sonnet nested none", model: "claude-sonnet-5-5", reasoning: &core.Reasoning{Effort: "none"}},
		{name: "sonnet nested off", model: "claude-sonnet-5-5", reasoning: &core.Reasoning{Effort: "off"}},
		{name: "sonnet flat none", model: "claude-sonnet-5-5", flat: `"none"`},
		{name: "sonnet flat off", model: "claude-sonnet-5-5", flat: `"off"`},
		{name: "fable nested max", model: "claude-fable-5", reasoning: &core.Reasoning{Effort: "max"}},
		{name: "fable nested none", model: "claude-fable-5", reasoning: &core.Reasoning{Effort: "none"}},
		{name: "fable nested off", model: "claude-fable-5", reasoning: &core.Reasoning{Effort: "off"}},
		{name: "fable flat none", model: "claude-fable-5", flat: `"none"`},
		{name: "fable flat off", model: "claude-fable-5", flat: `"off"`},
		// Prefixed ids route the same way and must floor the same way:
		// capability checks match bare prefixes only.
		{name: "prefixed fable nested max", model: "commandcode/claude-fable-5", reasoning: &core.Reasoning{Effort: "max"}},
		{name: "prefixed fable nested none", model: "commandcode/claude-fable-5", reasoning: &core.Reasoning{Effort: "none"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{
				"id":"msg_commandcode","type":"message","role":"assistant","model":"`+tt.model+`",
				"content":[{"type":"text","text":"hello"}],
				"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "none"})
			req := &core.ChatRequest{
				Model:     tt.model,
				Messages:  []core.Message{{Role: "user", Content: "hi"}},
				Reasoning: tt.reasoning,
			}
			if tt.flat != "" {
				req.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
					"reasoning_effort": json.RawMessage(tt.flat),
				})
			}
			original, err := json.Marshal(req)
			require.NoError(t, err)

			_, err = newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, req)
			require.NoError(t, err)

			body := capture.Last(t).JSON(t)
			assert.Equal(t, strings.TrimPrefix(tt.model, "commandcode/"), body["model"])
			after, err := json.Marshal(req)
			require.NoError(t, err)
			assert.JSONEq(t, string(original), string(after))
			if strings.HasSuffix(tt.model, "claude-fable-5") {
				outputConfig, ok := body["output_config"].(map[string]any)
				require.True(t, ok, "expected output_config, body: %v", body)
				assert.Equal(t, "low", outputConfig["effort"])
				return
			}
			// sonnet-5-5 rejects a disabled thinking block without also
			// thinking by default, so none sends no block at all.
			assert.NotContains(t, body, "thinking")
			assert.NotContains(t, body, "output_config")
		})
	}
}

// Explicit "none" and "off" stay thinking-off on the messages route.
func TestChatCompletion_MessagesRouteOffStaysOff(t *testing.T) {
	tests := []struct {
		name      string
		reasoning *core.Reasoning
		flat      string
	}{
		{name: "nested none", reasoning: &core.Reasoning{Effort: "none"}},
		{name: "flat none", flat: `"none"`},
		{name: "nested off", reasoning: &core.Reasoning{Effort: "off"}},
		{name: "flat off", flat: `"off"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{
				"id":"msg_commandcode","type":"message","role":"assistant","model":"claude-sonnet-5-5",
				"content":[{"type":"text","text":"hello"}],
				"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "low"})
			req := &core.ChatRequest{
				Model:     "claude-sonnet-5-5",
				Messages:  []core.Message{{Role: "user", Content: "hi"}},
				Reasoning: tt.reasoning,
			}
			if tt.flat != "" {
				req.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
					"reasoning_effort": json.RawMessage(tt.flat),
				})
			}

			_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, req)
			require.NoError(t, err)

			body := capture.Last(t).JSON(t)
			if thinking, ok := body["thinking"].(map[string]any); ok {
				assert.Equal(t, "disabled", thinking["type"], "explicit off effort must stay thinking-off, body: %v", body)
			}
			_, hasOutputConfig := body["output_config"]
			assert.False(t, hasOutputConfig, "no effort may be materialized for explicit off effort, body: %v", body)
		})
	}
}
