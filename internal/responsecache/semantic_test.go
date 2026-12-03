package responsecache

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/anthropicapi"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// mockEmbedder is an Embedder implementation for testing that returns a fixed vector.
type mockEmbedder struct {
	vector []float32
	err    error
	calls  int
}

func (m *mockEmbedder) Embed(_ context.Context, _ string) ([]float32, error) {
	m.calls++
	return m.vector, m.err
}

func (m *mockEmbedder) Close() error { return nil }

func (m *mockEmbedder) Identity() string { return "test\x00mock-model" }

func newTestSemanticMiddleware(threshold float64, maxConvMessages int, excludeSystem bool) (*semanticCacheMiddleware, *MapVecStore, *mockEmbedder) {
	store := NewMapVecStore()
	emb := &mockEmbedder{vector: []float32{1, 0, 0}}
	cfg := config.SemanticCacheConfig{
		SimilarityThreshold:     threshold,
		TTL:                     new(3600),
		MaxConversationMessages: new(maxConvMessages),
		ExcludeSystemPrompt:     excludeSystem,
	}
	m := newSemanticCacheMiddleware(emb, store, cfg, nil)
	return m, store, emb
}

func serveSemanticRequest(t *testing.T, m *semanticCacheMiddleware, body []byte, guardrailsHash string) *httptest.ResponseRecorder {
	t.Helper()
	c, rec := echotest.Post(t, "/v1/chat/completions", body)
	if guardrailsHash != "" {
		req := c.Request()
		c.SetRequest(req.WithContext(core.WithGuardrailsHash(req.Context(), guardrailsHash)))
	}
	err := m.Handle(&echoExchange{c: c}, body, func() error {
		return c.JSON(http.StatusOK, map[string]string{"answer": "42"})
	})
	require.NoError(t, err)

	return rec
}

func TestSemanticCacheMiddleware_CacheHit(t *testing.T) {
	m, store, _ := newTestSemanticMiddleware(0.90, 10, false)
	body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"What is 2+2?"}]}`)

	rec1 := serveSemanticRequest(t, m, body, "")
	require.Empty(t, rec1.Header().Get("X-Cache"))

	m.wg.Wait()
	require.Equal(t, 1, store.Len())

	rec2 := serveSemanticRequest(t, m, body, "")
	require.Equal(t, "HIT (semantic)", rec2.Header().Get("X-Cache"))
}

func TestSemanticCacheMiddleware_ParaphraseFinalUserSharesNamespace(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
	emb.vector = []float32{1, 0, 0}

	body1 := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"What is 2+2?"}]}`)
	body2 := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"What's two plus two?"}]}`)

	serveSemanticRequest(t, m, body1, "")
	m.wg.Wait()
	require.Equal(t, 1, store.Len())

	rec := serveSemanticRequest(t, m, body2, "")
	require.Equal(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
}

func TestSemanticCacheMiddleware_MultiTurnParaphraseLastUserHit(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
	emb.vector = []float32{1, 0, 0}

	body1 := []byte(`{"model":"gpt-4","messages":[
		{"role":"user","content":"Remember the number 7."},
		{"role":"assistant","content":"OK."},
		{"role":"user","content":"What is 2+2?"}
	]}`)
	body2 := []byte(`{"model":"gpt-4","messages":[
		{"role":"user","content":"Remember the number 7."},
		{"role":"assistant","content":"OK."},
		{"role":"user","content":"What's two plus two?"}
	]}`)

	serveSemanticRequest(t, m, body1, "")
	m.wg.Wait()
	require.Equal(t, 1, store.Len())

	rec := serveSemanticRequest(t, m, body2, "")
	require.Equal(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
}

func TestSemanticCacheMiddleware_MultimodalAttachmentIsolatesNamespace(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
	emb.vector = []float32{1, 0, 0}

	body1 := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":[
		{"type":"text","text":"describe the image"},
		{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}
	]}]}`)
	body2 := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":[
		{"type":"text","text":"describe the image"},
		{"type":"image_url","image_url":{"url":"https://example.com/b.png"}}
	]}]}`)

	serveSemanticRequest(t, m, body1, "")
	m.wg.Wait()
	require.Equal(t, 1, store.Len())

	rec := serveSemanticRequest(t, m, body2, "")
	require.NotEqual(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
}

// Earlier turns have to match exactly, tool calls and tool results included:
// the same question asked after a different tool exchange has another answer.
func TestSemanticCacheMiddleware_ToolHistoryIsolatesNamespace(t *testing.T) {
	const responsesParisSunny = `{"model":"gpt-4","input":[
		{"role":"user","content":"What is the weather like?"},
		{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Paris\"}"},
		{"type":"function_call_output","call_id":"call_1","output":"Sunny, 25C"}
	]}`
	tests := []struct {
		name  string
		path  string
		first string
		other string
	}{
		{
			name:  "responses function_call arguments",
			path:  "/v1/responses",
			first: responsesParisSunny,
			other: `{"model":"gpt-4","input":[
				{"role":"user","content":"What is the weather like?"},
				{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Oslo\"}"},
				{"type":"function_call_output","call_id":"call_1","output":"Sunny, 25C"}
			]}`,
		},
		{
			name:  "responses function_call_output",
			path:  "/v1/responses",
			first: responsesParisSunny,
			other: `{"model":"gpt-4","input":[
				{"role":"user","content":"What is the weather like?"},
				{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Paris\"}"},
				{"type":"function_call_output","call_id":"call_1","output":"Snow, -10C"}
			]}`,
		},
		{
			name: "chat tool_calls arguments",
			path: "/v1/chat/completions",
			first: `{"model":"gpt-4","messages":[
				{"role":"user","content":"What is the weather like?"},
				{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},
				{"role":"tool","tool_call_id":"call_1","content":"See the forecast."}
			]}`,
			other: `{"model":"gpt-4","messages":[
				{"role":"user","content":"What is the weather like?"},
				{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Oslo\"}"}}]},
				{"role":"tool","tool_call_id":"call_1","content":"See the forecast."}
			]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, store, _ := newTestSemanticMiddleware(0.90, 10, false)
			serve := func(body string) *httptest.ResponseRecorder {
				c, rec := echotest.Post(t, tt.path, []byte(body))
				require.NoError(t, m.Handle(&echoExchange{c: c}, []byte(body), func() error {
					return c.JSON(http.StatusOK, map[string]string{"answer": "42"})
				}))
				return rec
			}

			serve(tt.first)
			m.wg.Wait()
			require.Equal(t, 1, store.Len())

			assert.Empty(t, serve(tt.other).Header().Get("X-Cache"))
			assert.Equal(t, "HIT (semantic)", serve(tt.first).Header().Get("X-Cache"))
		})
	}
}

// /v1/messages reaches the cache as the chat translation of the Anthropic
// request, so the semantic layer keys it like a chat request: the system
// prompt and the tool_use / tool_result history have to match exactly, and
// only the last user text is matched by similarity.
func TestSemanticCacheMiddleware_MessagesPath(t *testing.T) {
	type conversation struct{ system, toolInput, toolResult, lastUser string }
	translated := func(t *testing.T, conv conversation) []byte {
		t.Helper()
		decoded, err := anthropicapi.DecodeMessagesRequest([]byte(`{"model":"claude-test","max_tokens":64,"system":"` + conv.system + `","messages":[
			{"role":"user","content":[{"type":"text","text":"What is the weather like?"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"` + conv.toolInput + `"}}]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_1","content":"` + conv.toolResult + `"},
				{"type":"text","text":"` + conv.lastUser + `"}
			]}
		]}`))
		require.NoError(t, err)
		req, err := anthropicapi.ToChatRequest(decoded)
		require.NoError(t, err)
		body, err := json.Marshal(req)
		require.NoError(t, err)
		return body
	}

	first := conversation{system: "Be brief.", toolInput: "Paris", toolResult: "Sunny, 25C", lastUser: "And tomorrow?"}
	tests := []struct {
		name    string
		other   conversation
		wantHit bool
	}{
		{name: "paraphrased last user text", other: conversation{system: "Be brief.", toolInput: "Paris", toolResult: "Sunny, 25C", lastUser: "What about tomorrow?"}, wantHit: true},
		{name: "system", other: conversation{system: "Be thorough.", toolInput: "Paris", toolResult: "Sunny, 25C", lastUser: "And tomorrow?"}},
		{name: "tool_use input", other: conversation{system: "Be brief.", toolInput: "Oslo", toolResult: "Sunny, 25C", lastUser: "And tomorrow?"}},
		{name: "tool_result", other: conversation{system: "Be brief.", toolInput: "Paris", toolResult: "Snow, -10C", lastUser: "And tomorrow?"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
			serve := func(body []byte) string {
				c, rec := echotest.Post(t, "/v1/messages", body)
				require.NoError(t, m.Handle(&echoExchange{c: c}, body, func() error {
					return c.JSON(http.StatusOK, map[string]string{"type": "message"})
				}))
				return rec.Header().Get("X-Cache")
			}

			require.Empty(t, serve(translated(t, first)))
			m.wg.Wait()
			require.Equal(t, 1, emb.calls)
			require.Equal(t, 1, store.Len())

			got := serve(translated(t, tt.other))
			if tt.wantHit {
				assert.Equal(t, "HIT (semantic)", got)
			} else {
				assert.Empty(t, got)
			}
		})
	}
}

// Gemini generateContent reaches the cache as its chat translation, like
// /v1/messages, but its path names the model, so no fixed path lists it. The
// model is part of the cache parameters: the same prompt for another model
// must miss.
func TestSemanticCacheMiddleware_GeminiGenerateContentPath(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
	serve := func(path, userText string) string {
		body := []byte(`{"model":"gpt-test","messages":[{"role":"user","content":"` + userText + `"}]}`)
		c, rec := echotest.Post(t, path, body)
		require.NoError(t, m.Handle(&echoExchange{c: c}, body, func() error {
			return c.JSON(http.StatusOK, map[string]any{"candidates": []any{}})
		}))
		m.wg.Wait()
		return rec.Header().Get("X-Cache")
	}

	// Token counting is not a generation and is never looked up or stored.
	require.Empty(t, serve("/v1beta/models/openai/gpt-test:countTokens", "What is the capital of France?"))
	require.Zero(t, emb.calls)
	require.Zero(t, store.Len())

	const generate = "/v1beta/models/openai/gpt-test:generateContent"
	require.Empty(t, serve(generate, "What is the capital of France?"))
	require.Equal(t, 1, store.Len())
	assert.Equal(t, "HIT (semantic)", serve(generate, "Which city is the capital of France?"))
	assert.Empty(t, serve("/v1beta/models/openai/gpt-other:generateContent", "What is the capital of France?"))
}

// A streamed Messages reply cannot be stored yet, so its lookup is skipped
// rather than spending an embedding call that can never hit.
func TestSemanticCacheMiddleware_StreamedMessagesSkipLookup(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
	body := []byte(`{"model":"claude-test","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`)

	c, _ := echotest.Post(t, messagesPath, body)
	called := false
	require.NoError(t, m.Handle(&echoExchange{c: c}, body, func() error {
		called = true
		return nil
	}))
	m.wg.Wait()

	assert.True(t, called)
	assert.Zero(t, emb.calls)
	assert.Zero(t, store.Len())
}

func TestSemanticCacheMiddleware_CacheMissOnLowScore(t *testing.T) {
	store := NewMapVecStore()
	emb := &mockEmbedder{}

	m := newSemanticCacheMiddleware(emb, store, config.SemanticCacheConfig{
		SimilarityThreshold:     0.99,
		TTL:                     new(3600),
		MaxConversationMessages: new(10),
	}, nil)

	body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"hello"}]}`)

	emb.vector = []float32{1, 0, 0}
	serveSemanticRequest(t, m, body, "")
	m.wg.Wait()

	emb.vector = []float32{0, 1, 0}
	rec := serveSemanticRequest(t, m, body, "")
	require.NotEqual(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
}

func TestSemanticCacheMiddleware_ParamsHashIsolation_Temperature(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
	emb.vector = []float32{1, 0, 0}

	temp1 := 0.5
	temp2 := 1.0
	body1, _ := json.Marshal(map[string]any{
		"model":       "gpt-4",
		"temperature": temp1,
		"messages":    []map[string]string{{"role": "user", "content": "same prompt"}},
	})
	body2, _ := json.Marshal(map[string]any{
		"model":       "gpt-4",
		"temperature": temp2,
		"messages":    []map[string]string{{"role": "user", "content": "same prompt"}},
	})

	serveSemanticRequest(t, m, body1, "")
	m.wg.Wait()
	require.Equal(t, 1, store.Len())

	rec := serveSemanticRequest(t, m, body2, "")
	require.NotEqual(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
}

func TestComputeParamsHash_StreamIncludeUsageChangesHash(t *testing.T) {
	base := []byte(`{"model":"gpt-4","stream":true,"messages":[{"role":"user","content":"same prompt"}]}`)
	withUsage := []byte(`{"model":"gpt-4","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"same prompt"}]}`)
	plan := &core.Workflow{
		Mode:         core.ExecutionModeTranslated,
		ProviderType: "openai",
		Resolution: &core.RequestModelResolution{
			ResolvedSelector: core.ModelSelector{Provider: "openai", Model: "gpt-4"},
		},
	}

	first := computeParamsHash(base, "/v1/chat/completions", plan, "", "", false)
	second := computeParamsHash(withUsage, "/v1/chat/completions", plan, "", "", false)

	require.NotEqual(t, second, first)
}

func TestComputeParamsHash_StreamModeChangesHash(t *testing.T) {
	base := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"same prompt"}]}`)
	streaming := []byte(`{"model":"gpt-4","stream":true,"messages":[{"role":"user","content":"same prompt"}]}`)
	plan := &core.Workflow{
		Mode:         core.ExecutionModeTranslated,
		ProviderType: "openai",
		Resolution: &core.RequestModelResolution{
			ResolvedSelector: core.ModelSelector{Provider: "openai", Model: "gpt-4"},
		},
	}

	first := computeParamsHash(base, "/v1/chat/completions", plan, "", "", false)
	second := computeParamsHash(streaming, "/v1/chat/completions", plan, "", "", false)

	require.NotEqual(t, second, first)
}

func TestSemanticCacheMiddleware_GuardrailsHashIsolation(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
	emb.vector = []float32{1, 0, 0}

	body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"medical question"}]}`)

	serveSemanticRequest(t, m, body, "guardrails-v1-hash")
	m.wg.Wait()
	require.Equal(t, 1, store.Len())

	rec := serveSemanticRequest(t, m, body, "guardrails-v2-hash")
	require.NotEqual(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
}

func TestSemanticCacheMiddleware_DynamicGuardrailsIsolation(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, false)
	emb.vector = []float32{1, 0, 0}

	body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"user PII data"}]}`)

	serveSemanticRequest(t, m, body, "hash-user-a-pii-rule")
	m.wg.Wait()
	require.Equal(t, 1, store.Len())

	rec := serveSemanticRequest(t, m, body, "hash-user-b-different-pii-rule")
	require.NotEqual(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
}

func TestSemanticCacheMiddleware_ConversationThreshold_Skipped(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 2, false)
	emb.vector = []float32{1, 0, 0}

	longConvBody := []byte(`{"model":"gpt-4","messages":[
		{"role":"user","content":"msg1"},
		{"role":"assistant","content":"resp1"},
		{"role":"user","content":"msg2"},
		{"role":"assistant","content":"resp2"},
		{"role":"user","content":"msg3"}
	]}`)

	serveSemanticRequest(t, m, longConvBody, "")
	m.wg.Wait()

	require.Equal(t, 0, store.Len())
}

func TestSemanticCacheMiddleware_ExcludeSystemPrompt(t *testing.T) {
	m, store, emb := newTestSemanticMiddleware(0.90, 10, true)
	emb.vector = []float32{1, 0, 0}

	body := []byte(`{"model":"gpt-4","messages":[
		{"role":"system","content":"You are a helpful assistant."},
		{"role":"user","content":"what is 2+2"}
	]}`)

	serveSemanticRequest(t, m, body, "")
	m.wg.Wait()
	require.Equal(t, 1, store.Len())

	rec := serveSemanticRequest(t, m, body, "")
	require.Equal(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
}

func TestSemanticCacheMiddleware_StreamingMissPopulatesStreamingSemanticCacheOnly(t *testing.T) {
	m, store, _ := newTestSemanticMiddleware(0.90, 10, false)
	streamBody := []byte(`{"model":"gpt-4","stream":true,"messages":[{"role":"user","content":"semantic-stream-cache"}]}`)
	jsonBody := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"semantic-stream-cache"}]}`)
	rawStream := []byte(
		"data: {\"id\":\"chatcmpl-semantic-stream\",\"object\":\"chat.completion.chunk\",\"created\":1234567890,\"model\":\"gpt-4\",\"provider\":\"openai\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Semantic\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"id\":\"chatcmpl-semantic-stream\",\"object\":\"chat.completion.chunk\",\"created\":1234567890,\"model\":\"gpt-4\",\"provider\":\"openai\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" cache\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2,\"total_tokens\":9}}\n\n" +
			"data: [DONE]\n\n",
	)
	handlerCalls := 0

	run := func(body []byte) *httptest.ResponseRecorder {
		t.Helper()
		c, rec := echotest.Post(t, "/v1/chat/completions", body)
		err := m.Handle(&echoExchange{c: c}, body, func() error {
			handlerCalls++
			if isStreamingRequest(c.Request().URL.Path, body) {
				c.Response().Header().Set("Content-Type", "text/event-stream")
				c.Response().WriteHeader(http.StatusOK)
				_, _ = c.Response().Write(rawStream)
				return nil
			}
			return c.JSON(http.StatusOK, map[string]string{"mode": "json"})
		})
		require.NoError(t, err)

		return rec
	}

	rec1 := run(streamBody)
	require.Empty(t, rec1.Header().Get("X-Cache"))

	m.wg.Wait()

	require.Equal(t, 1, store.Len())

	rec2 := run(jsonBody)
	require.Empty(t, rec2.Header().Get("X-Cache"))
	require.Equal(t, "application/json", rec2.Header().Get("Content-Type"))
	require.Contains(t, rec2.Body.String(), `"mode":"json"`, "non-streaming miss body = %q, want JSON response", rec2.Body.String())
	require.Equal(t, 2, handlerCalls)

	m.wg.Wait()

	require.Equal(t, 2, store.Len())

	rec3 := run(streamBody)
	require.Equal(t, "HIT (semantic)", rec3.Header().Get("X-Cache"))
	require.Equal(t, "text/event-stream", rec3.Header().Get("Content-Type"))
	require.Equal(t, rawStream, rec3.Body.Bytes())
	require.Equal(t, 2, handlerCalls)

	rec4 := run(jsonBody)
	require.Equal(t, "HIT (semantic)", rec4.Header().Get("X-Cache"))
	require.Equal(t, "application/json", rec4.Header().Get("Content-Type"))
	require.Contains(t, rec4.Body.String(), `"mode":"json"`, "non-streaming semantic hit body = %q, want cached JSON response", rec4.Body.String())
	require.Equal(t, 2, handlerCalls)
}

func TestSemanticCacheMiddleware_InvalidStreamingBodySkipsSemanticCacheWrite(t *testing.T) {
	m, store, _ := newTestSemanticMiddleware(0.90, 10, false)
	body := []byte(`{"model":"gpt-4","stream":true,"messages":[{"role":"user","content":"semantic-invalid-stream"}]}`)
	invalidStream := []byte(
		": keep-alive\n\n" +
			"data: {\"id\":\"chatcmpl-semantic-invalid\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n",
	)
	handlerCalls := 0

	run := func() *httptest.ResponseRecorder {
		t.Helper()
		c, rec := echotest.Post(t, "/v1/chat/completions", body)
		err := m.Handle(&echoExchange{c: c}, body, func() error {
			handlerCalls++
			c.Response().Header().Set("Content-Type", "text/event-stream")
			c.Response().WriteHeader(http.StatusOK)
			_, _ = c.Response().Write(invalidStream)
			return nil
		})
		require.NoError(t, err)

		return rec
	}

	rec1 := run()
	require.Empty(t, rec1.Header().Get("X-Cache"))

	m.wg.Wait()

	require.Equal(t, 0, store.Len())

	rec2 := run()
	require.Empty(t, rec2.Header().Get("X-Cache"))
	require.Equal(t, 2, handlerCalls)
}

func TestSemanticCacheMiddleware_NoCacheControlSkip(t *testing.T) {
	m, store, _ := newTestSemanticMiddleware(0.90, 10, false)
	body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"no-store test"}]}`)
	c, _ := echotest.Post(t, "/v1/chat/completions", body, echotest.WithHeader("Cache-Control", "no-store"))

	handlerCalled := false
	err := m.Handle(&echoExchange{c: c}, body, func() error {
		handlerCalled = true
		return c.JSON(http.StatusOK, map[string]string{"r": "1"})
	})
	require.NoError(t, err)

	m.wg.Wait()

	require.Equal(t, 0, store.Len())
	require.True(t, handlerCalled)
}

func TestSemanticCacheMiddleware_HeaderThresholdOverride(t *testing.T) {
	// Against the cached {1, 0, 0}, near has cosine similarity ~0.9986 and
	// far ~0.9507; the configured threshold is 0.99.
	near := []float32{0.95, 0.05, 0}
	far := []float32{0.95, 0.31, 0}
	tests := []struct {
		name      string
		vector    []float32
		header    string
		wantCache string
	}{
		{name: "near hits at configured threshold", vector: near, wantCache: CacheHeaderSemantic},
		{name: "higher header tightens matching", vector: near, header: "0.9999", wantCache: ""},
		{name: "far misses at configured threshold", vector: far, wantCache: ""},
		{name: "lower header cannot loosen matching", vector: far, header: "0.50", wantCache: ""},
		{name: "tiny header cannot loosen matching", vector: far, header: "0.0001", wantCache: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewMapVecStore()
			emb := &mockEmbedder{}

			m := newSemanticCacheMiddleware(emb, store, config.SemanticCacheConfig{
				SimilarityThreshold:     0.99,
				TTL:                     new(3600),
				MaxConversationMessages: new(10),
			}, nil)

			body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"hello"}]}`)

			emb.vector = []float32{1, 0, 0}
			serveSemanticRequest(t, m, body, "")
			m.wg.Wait()

			emb.vector = tt.vector

			var opts []echotest.Option
			if tt.header != "" {
				opts = append(opts, echotest.WithHeader("X-Cache-Semantic-Threshold", tt.header))
			}
			c, rec := echotest.Post(t, "/v1/chat/completions", body, opts...)
			err := m.Handle(&echoExchange{c: c}, body, func() error {
				return c.JSON(http.StatusOK, map[string]string{"r": "1"})
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantCache, rec.Header().Get("X-Cache"))
		})
	}
}

func TestSemanticCacheMiddleware_TTLExpiry(t *testing.T) {
	store := NewMapVecStore()
	current := time.Now()
	store.now = func() time.Time { return current }
	emb := &mockEmbedder{vector: []float32{1, 0, 0}}

	m := newSemanticCacheMiddleware(emb, store, config.SemanticCacheConfig{
		SimilarityThreshold:     0.90,
		TTL:                     new(1),
		MaxConversationMessages: new(10),
	}, nil)

	body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"expiry test"}]}`)
	serveSemanticRequest(t, m, body, "")
	m.wg.Wait()

	require.Equal(t, 1, store.Len())

	current = current.Add(2 * time.Second)
	err := store.DeleteExpired(context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, store.Len())
}

func TestMapVecStore_DeleteExpiredOnlyRemovesExpired(t *testing.T) {
	store := NewMapVecStore()
	ctx := context.Background()

	_ = store.Insert(ctx, "key-expired", []float32{1, 0}, nil, "ph", -1*time.Second)
	_ = store.Insert(ctx, "key-live", []float32{0, 1}, nil, "ph", time.Hour)

	_ = store.DeleteExpired(ctx)

	require.Equal(t, 1, store.Len())

	results, _ := store.Search(ctx, []float32{0, 1}, "ph", 1)
	require.NotEmpty(t, results)
	require.Equal(t, "key-live", results[0].Key)
}

func TestShouldSkipAllCacheHeaders_CacheControl(t *testing.T) {
	for _, cacheControl := range []string{"private, no-store, max-age=0", "private, no-cache, max-age=0"} {
		header := http.Header{"Cache-Control": []string{cacheControl}}
		require.True(t, shouldSkipAllCacheHeaders(header.Get), "Cache-Control: %s", cacheControl)
	}
}

func TestSemanticCacheMiddleware_HitMarksRequestLogEntryCacheType(t *testing.T) {
	m, _, _ := newTestSemanticMiddleware(0.90, 10, false)
	body := []byte(`{"model":"gpt-4","messages":[{"role":"user","content":"semantic-cache-type"}]}`)

	rec1 := serveSemanticRequest(t, m, body, "")
	require.Empty(t, rec1.Header().Get("X-Cache"))

	m.wg.Wait()

	entry := &requestlog.LogEntry{ID: "semantic-request-log-entry"}
	c, rec := echotest.Post(t, "/v1/chat/completions", body, echotest.WithValue(string(requestlog.LogEntryKey), entry))
	err := m.Handle(&echoExchange{c: c}, body, func() error {
		return c.JSON(http.StatusOK, map[string]string{"answer": "42"})
	})
	require.NoError(t, err)
	require.Equal(t, "HIT (semantic)", rec.Header().Get("X-Cache"))
	require.Equal(t, requestlog.CacheTypeSemantic, entry.CacheType)
}
