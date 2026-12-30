package opencodego

import (
	"context"
	"fmt"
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
	return newHTTPTestProvider("sk-opencode", serverURL, client, llmclient.Hooks{})
}

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:   Registration,
		Type:           "opencode_go",
		DefaultBaseURL: "https://opencode.ai/zen/go/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
		Embeddings: false,
	})
	providertest.AssertNoNativeSurfaces(t, newTestProvider("", nil))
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
		{name: "prefixed fable nested max", model: "opencode_go/claude-fable-5", reasoning: &core.Reasoning{Effort: "max"}},
		{name: "prefixed fable nested none", model: "opencode_go/claude-fable-5", reasoning: &core.Reasoning{Effort: "none"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{
				"id":"msg_opencode","type":"message","role":"assistant","model":"`+tt.model+`",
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
			assert.Equal(t, strings.TrimPrefix(tt.model, "opencode_go/"), body["model"])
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

// The messages route does not inject the chat-route default effort.
func TestChatCompletion_MessagesRouteDoesNotInjectDefaultEffort(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"msg_opencode","type":"message","role":"assistant","model":"claude-sonnet-5-5",
		"content":[{"type":"text","text":"hello"}],
		"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "low"})

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, &core.ChatRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)

	body := capture.Last(t).JSON(t)
	assert.NotContains(t, body, "thinking")
	assert.NotContains(t, body, "output_config")
}

func TestChatCompletion_AnthropicStyleModel_UsesMessages(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"msg_opencode",
		"model":"qwen3.7-max",
		"content":[{"type":"text","text":"hello"}],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":5,"output_tokens":2}
	}`)

	resp, err := newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "qwen3.7-max",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)

	req := capture.Last(t)
	assert.Equal(t, "/messages", req.Path)
	assert.Equal(t, "sk-opencode", req.Header.Get("x-api-key"))
	assert.Empty(t, req.Header.Get("Authorization"))
	assert.NotEmpty(t, req.Header.Get("anthropic-version"))
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "hello", resp.Choices[0].Message.Content)
}

func TestSetBaseURL_UpdatesBothDialectClients(t *testing.T) {
	server, capture := headerServer(t)
	p := newTestProvider("http://initial.invalid/v1", server.Client())
	p.SetBaseURL(server.URL)

	for _, model := range []string{"glm-5.1", "qwen3.7-max"} {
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
		name     string
		model    string
		wantPath string
	}{
		{"openai-style", "glm-5.1", "/chat/completions"},
		{"anthropic-style", "qwen3.7-max", "/messages"},
		{"prefixed anthropic-style", "opencode_go/qwen3.7-max", "/messages"},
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

func TestStreamChatCompletion_MessagesUsesOpenCodeProviderName(t *testing.T) {
	server, _ := providertest.SSEServer(t,
		"event: message_start\n"+
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"qwen3.7-max\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n"+
			"event: message_stop\n"+
			"data: {\"type\":\"message_stop\"}\n\n",
	)

	stream, err := newTestProvider(server.URL, server.Client()).StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "qwen3.7-max",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)
	out, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	assert.Contains(t, string(out), `"provider":"opencode_go"`)
}

func TestMessagesModels_ClaudePrefixRoutesToMessages(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "")
	p := newTestProvider("", nil)

	assert.True(t, p.usesMessages("claude-sonnet-5-5"))
	assert.True(t, p.usesMessages("claude-opus-4-8"))
	assert.True(t, p.usesMessages("claude-haiku-5-5"))
	assert.True(t, p.usesMessages("opencode_go/claude-sonnet-5-5"))
	assert.True(t, p.usesMessages("qwen3.7-max"))
	assert.False(t, p.usesMessages("glm-5.1"))
	assert.False(t, p.usesMessages("deepseek-v4.1-flash-fast"))
}

func TestMessagesModels_NonEmptyOverrideDisablesClaudePrefix(t *testing.T) {
	for _, override := range []string{"foo-model", "qwen3.7-max"} {
		t.Run(override, func(t *testing.T) {
			t.Setenv(messagesModelsEnvVar, override)
			p := newTestProvider("", nil)

			assert.True(t, p.usesMessages(override))
			assert.Equal(t, override == "foo-model", p.usesMessages("foo-model"))
			assert.False(t, p.usesMessages("claude-sonnet-5-5"),
				"override %q must disable the claude prefix rule", override)
			assert.Equal(t, override == "qwen3.7-max", p.usesMessages("qwen3.7-max"))
		})
	}
}

func TestMessagesModels_EmptyOverrideKeepsClaudePrefix(t *testing.T) {
	for _, value := range []string{"", ",", "  "} {
		t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
			t.Setenv(messagesModelsEnvVar, value)
			p := newTestProvider("", nil)

			assert.True(t, p.usesMessages("claude-sonnet-5-5"),
				"empty override %q must not disable the prefix rule", value)
			assert.True(t, p.usesMessages("qwen3.7-max"))
		})
	}
}

func TestMessagesModels_EnvOverride(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "foo-model, bar-model ")
	p := newTestProvider("", nil)

	assert.True(t, p.usesMessages("foo-model"))
	assert.True(t, p.usesMessages("bar-model"))
	assert.False(t, p.usesMessages("qwen3.7-max"))
	assert.True(t, p.usesMessages("opencode_go/foo-model"))
}

func TestMessagesModels_MixedExactAndGlobOverride(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "foo-model, claude-*")
	p := newTestProvider("", nil)

	assert.True(t, p.usesMessages("foo-model"))
	assert.True(t, p.usesMessages("claude-sonnet-5-5"))
	assert.False(t, p.usesMessages("qwen3.7-max"))
	assert.False(t, p.usesMessages("glm-5.1"))
}

func TestMessagesModels_TrailingStarUsesGlobRule(t *testing.T) {
	routing := splitMessagesPatterns([]string{"vendor/*", "claude-*"})

	assert.Empty(t, routing.exact)
	assert.ElementsMatch(t, []string{"vendor/*", "claude-*"}, routing.globs)
}

func TestMessagesModels_GlobWildcardDoesNotCrossSlash(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "claude-*")
	p := newTestProvider("", nil)

	assert.True(t, p.usesMessages("claude-sonnet"))
	assert.False(t, p.usesMessages("claude-sonnet/variant"))

	t.Setenv(messagesModelsEnvVar, "vendor/*")
	p = newTestProvider("", nil)

	assert.True(t, p.usesMessages("vendor/model-x"))
	assert.False(t, p.usesMessages("vendor/a/b"))
}

func TestMessagesModels_InvalidGlobDropped(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "[, claude-*")
	p := newTestProvider("", nil)

	// The broken glob is dropped (with a warning), never matches, and
	// does not disturb the valid entries after it.
	assert.False(t, p.usesMessages("["))
	assert.False(t, p.usesMessages(""))
	assert.True(t, p.usesMessages("claude-sonnet-5-5"))
	assert.False(t, p.usesMessages("qwen3.7-max"))
}

func TestMessagesModels_AllInvalidOverrideKeepsDefaults(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "[")
	p := newTestProvider("", nil)

	// Every override entry was dropped, so routing falls back to the
	// default list instead of silently disabling /messages entirely.
	assert.True(t, p.usesMessages("qwen3.7-max"))
	assert.True(t, p.usesMessages("claude-sonnet-5-5"))
}

func TestMessagesModels_GlobMetacharacters(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		model   string
		want    bool
	}{
		{pattern: "claude-?", model: "claude-5", want: true},
		{pattern: "claude-?", model: "claude-sonnet", want: false},
		{pattern: "claude-[a-z]", model: "claude-a", want: true},
		{pattern: "claude-[a-z]", model: "claude-5", want: false},
		{pattern: "vendor/*", model: "vendor/model-x", want: true},
	} {
		t.Run(tc.pattern+" vs "+tc.model, func(t *testing.T) {
			t.Setenv(messagesModelsEnvVar, tc.pattern)
			p := newTestProvider("", nil)
			assert.Equal(t, tc.want, p.usesMessages(tc.model))
		})
	}
}

func TestMessagesModels_NamespacedExactEntry(t *testing.T) {
	t.Setenv(messagesModelsEnvVar, "vendor/model-x")
	p := newTestProvider("", nil)

	assert.True(t, p.usesMessages("vendor/model-x"))
	assert.True(t, p.usesMessages("opencode_go/vendor/model-x"))
	assert.False(t, p.usesMessages("model-x"))
}

func TestMessagesModels_DedupeBareCandidate(t *testing.T) {
	// Single-slash prefixed id: the stripped candidate equals the bare
	// id. The dedupe guard keeps the fixed-size array from holding the
	// same candidate twice; routing itself is unaffected either way
	// (bounded at 3 slots), so this pins behavior, not the guard.
	t.Setenv(messagesModelsEnvVar, "claude-*")
	p := newTestProvider("", nil)

	assert.True(t, p.usesMessages("opencode_go/claude-sonnet-5-5"))
	assert.True(t, p.usesMessages("claude-sonnet-5-5"))
}

func TestUsesMessagesEndpoint(t *testing.T) {
	for endpoint, want := range map[string]bool{
		"messages":              true,
		"/messages?beta=true":   true,
		"messages/count_tokens": true,
		"chat/completions":      false,
		"responses":             false,
		"other/messages":        false,
		"messages-other":        false,
		// Deliberate contract: a leading v1/ segment is not the
		// Anthropic-native path; gateway routes normalize or reject
		// it before Passthrough, direct callers must not send it.
		"v1/messages": false,
		"":            false,
	} {
		t.Run(endpoint, func(t *testing.T) {
			assert.Equal(t, want, usesMessagesEndpoint(endpoint))
		})
	}
}

var benchmarkUsesMessagesResult bool

func BenchmarkUsesMessages(b *testing.B) {
	p := &Provider{messagesRoutes: splitMessagesPatterns([]string{
		"qwen3.7-max",
		"claude-*",
		"preview-[ab]",
	})}
	tests := []struct {
		name  string
		model string
	}{
		{name: "exact", model: "qwen3.7-max"},
		{name: "prefix", model: "claude-sonnet-5-5"},
		{name: "complex_glob", model: "preview-a"},
		{name: "no_match", model: "glm-5.1"},
	}
	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchmarkUsesMessagesResult = p.usesMessages(tt.model)
			}
		})
	}
}
