package cortecs

import (
	"context"
	"encoding/json"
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

func newTestProvider(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) *Provider {
	opts := providertest.Options(hooks)
	opts.HTTPClient = client
	return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts).(*Provider)
}

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:    Registration,
		Type:            "cortecs",
		DefaultBaseURL:  "https://api.cortecs.ai/v1",
		NativeResponses: true,
		Embeddings:      true,
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			return newTestProvider(apiKey, baseURL, client, hooks)
		},
	})
}

func TestUnsupportedNativeSurfaces(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "cortecs-key"}, providers.ProviderOptions{})
	_, ok := any(provider).(core.NativeBatchProvider)
	assert.False(t, ok, "provider should not implement core.NativeBatchProvider")
	_, ok = any(provider).(core.NativeFileProvider)
	assert.False(t, ok, "provider should not implement core.NativeFileProvider")
	_, ok = any(provider).(core.AudioTranslationProvider)
	assert.False(t, ok, "provider should not implement core.AudioTranslationProvider")
	_, ok = any(provider).(core.AudioVoicesProvider)
	assert.False(t, ok, "provider should not implement core.AudioVoicesProvider")
	_, ok = any(provider).(core.NativeResponseLifecycleProvider)
	assert.False(t, ok, "provider should not implement core.NativeResponseLifecycleProvider")
}

func TestChatCompletion_MapsReasoningToReasoningEffort(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newTestProvider("cortecs-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:     "gpt-oss-120b",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: " HIGH "},
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.NotContains(t, sent, "reasoning")
	assert.Equal(t, "high", sent["reasoning_effort"])
}

func TestChatCompletion_DropsEmptyReasoning(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newTestProvider("cortecs-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:     "gpt-oss-120b",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: " "},
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.NotContains(t, sent, "reasoning")
	assert.NotContains(t, sent, "reasoning_effort")
}

func TestAdaptChatRequest_DoesNotMutateCallerRequest(t *testing.T) {
	reasoning := &core.Reasoning{Effort: "medium"}
	reasoningSnapshot := *reasoning
	extra := core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
		"x_trace": json.RawMessage(`"keep"`),
	})
	extraSnapshot, err := json.Marshal(extra)
	require.NoError(t, err)
	req := &core.ChatRequest{
		Model:       "gpt-oss-120b",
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
	receivedExtra, err := json.Marshal(req.ExtraFields)
	require.NoError(t, err)
	assert.JSONEq(t, string(extraSnapshot), string(receivedExtra))
}

func TestAdaptChatRequest_NilRequest(t *testing.T) {
	adapted, err := adaptChatRequest(nil)
	require.NoError(t, err)
	assert.Nil(t, adapted)
}

func TestResponses_RejectsBackgroundCreate(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ResponsesJSON)
	provider := newTestProvider("cortecs-key", server.URL, server.Client(), llmclient.Hooks{})
	req := &core.ResponsesRequest{
		Model: providertest.Model,
		Input: providertest.Prompt,
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"background": json.RawMessage(`true`),
		}),
	}

	_, err := provider.Responses(t.Context(), req)
	providertest.AssertUnsupported(t, err)
	_, err = provider.StreamResponses(t.Context(), req)
	providertest.AssertUnsupported(t, err)
	assert.Zero(t, capture.Count(), "background responses must not reach Cortecs")
}

func TestMediaRoutes(t *testing.T) {
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/images/generations": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"aGVsbG8="}]}`))
		},
		"/images/edits": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"ZWRpdA=="}]}`))
		},
		"/audio/speech": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("mp3-bytes"))
		},
		"/audio/transcriptions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"hello"}`))
		},
	})
	provider := newTestProvider("cortecs-key", server.URL, server.Client(), llmclient.Hooks{})

	image, err := provider.CreateImage(t.Context(), &core.ImageGenerationRequest{
		Model: "gemini-2.5-flash-image", Prompt: "a red cube",
	})
	require.NoError(t, err)
	require.Len(t, image.Data, 1)
	assert.Equal(t, "/images/generations", capture.Last(t).Path)
	assert.Equal(t, "Bearer cortecs-key", capture.Last(t).Header.Get("Authorization"))
	assert.Equal(t, "gemini-2.5-flash-image", capture.Last(t).JSON(t)["model"])

	edit, err := provider.CreateImageEdit(t.Context(), &core.ImageEditRequest{
		Model:  "gemini-2.5-flash-image",
		Prompt: "make it blue",
		Images: []core.ImageFile{{Filename: "in.png", ContentType: "image/png", Data: []byte("png")}},
	})
	require.NoError(t, err)
	require.Len(t, edit.Data, 1)
	editReq := capture.Last(t)
	assert.Equal(t, "/images/edits", editReq.Path)
	assert.Contains(t, string(editReq.Body), "make it blue")
	assert.Contains(t, string(editReq.Body), "image/png")

	speech, err := provider.CreateSpeech(t.Context(), &core.AudioSpeechRequest{
		Model: "voxtral-mini-tts-2603", Input: "hi", Voice: "en_paul_neutral",
	})
	require.NoError(t, err)
	assert.Equal(t, []byte("mp3-bytes"), providertest.AudioBytes(t, speech))
	assert.Equal(t, "/audio/speech", capture.Last(t).Path)
	assert.Equal(t, "voxtral-mini-tts-2603", capture.Last(t).JSON(t)["model"])

	transcription, err := provider.CreateTranscription(t.Context(), &core.AudioTranscriptionRequest{
		Model: "whisper-large-v3-turbo", Filename: "a.mp3", File: []byte("audio"),
	})
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"text":"hello"}`), transcription.Data)
	transcriptionReq := capture.Last(t)
	assert.Equal(t, "/audio/transcriptions", transcriptionReq.Path)
	assert.Equal(t, "Bearer cortecs-key", transcriptionReq.Header.Get("Authorization"))
	assert.True(t, strings.HasPrefix(transcriptionReq.Header.Get("Content-Type"), "multipart/form-data;"))
}

func TestPassthrough_ForwardsOpaqueRequest(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusAccepted, `{"accepted":true}`)
	provider := newTestProvider("cortecs-key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.Passthrough(context.Background(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "chat/completions?trace=true",
		Body:     io.NopCloser(strings.NewReader(`{"model":"gpt-oss-120b"}`)),
		Headers:  http.Header{"Content-Type": {"application/json"}, "X-Cortecs-Test": {"kept"}},
	})
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, `{"accepted":true}`, string(body))

	req := capture.Last(t)
	assert.Equal(t, "/chat/completions", req.Path)
	assert.Equal(t, "true", req.Query.Get("trace"))
	assert.Equal(t, "Bearer cortecs-key", req.Header.Get("Authorization"))
	assert.Equal(t, "application/json", req.Header.Get("Content-Type"))
	assert.Equal(t, "kept", req.Header.Get("X-Cortecs-Test"))
	assert.Equal(t, `{"model":"gpt-oss-120b"}`, string(req.Body))
}
