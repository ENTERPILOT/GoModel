package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

const liveTranslateModel = "gemini-3.5-live-translate-preview"

func translationRequest(model string) *core.RealtimeRequest {
	return &core.RealtimeRequest{Model: model, Intent: core.RealtimeIntentTranslation}
}

func TestRealtimeTarget(t *testing.T) {
	const apiKey = "gemini-secret-key"

	tests := []struct {
		name    string
		baseURL string
		want    string
	}{
		{
			name: "default host",
			want: "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent",
		},
		{
			name:    "openai-compatible base url",
			baseURL: "https://generativelanguage.googleapis.com/v1beta/openai",
			want:    "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent",
		},
		{
			name:    "plain http base with a proxy prefix and another version",
			baseURL: "http://localhost:9000/gemini/v1alpha/",
			want:    "ws://localhost:9000/gemini/ws/google.ai.generativelanguage.v1alpha.GenerativeService.BidiGenerateContent",
		},
		{
			name:    "base without a version",
			baseURL: "http://localhost:9000",
			want:    "ws://localhost:9000/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := New(providers.ProviderConfig{APIKey: apiKey, BaseURL: tt.baseURL}, providertest.Options(llmclient.Hooks{})).(*Provider)
			target, err := p.RealtimeTarget(context.Background(), translationRequest(" models/"+liveTranslateModel+" "))
			require.NoError(t, err)

			assert.Equal(t, tt.want, target.URL)
			// The key travels in a header, never in the URL, which is logged.
			assert.Equal(t, apiKey, target.Headers.Get("x-goog-api-key"))
			assert.NotContains(t, target.URL, apiKey)
			// Gemini's own usage reports bill the session; audio the translator
			// may refuse is not metered on the side.
			assert.False(t, target.MeterInputAudio)
			_, reportsUsage := target.Translator.(core.RealtimeUsageReporter)
			assert.True(t, reportsUsage)
			assert.Empty(t, target.PinSessionModel)
			assert.NotNil(t, target.HTTPClient)
			require.NotNil(t, target.Translator)
			assert.Equal(t, liveTranslateModel, target.Translator.(*liveTranslator).model)
		})
	}
}

func TestRealtimeTargetReturnsAFreshTranslatorPerSession(t *testing.T) {
	// The translator holds one session's state, so two sessions must not share it.
	p := newTestProvider("key", nil, llmclient.Hooks{})
	first, err := p.RealtimeTarget(context.Background(), translationRequest(liveTranslateModel))
	require.NoError(t, err)
	second, err := p.RealtimeTarget(context.Background(), translationRequest(liveTranslateModel))
	require.NoError(t, err)
	assert.NotSame(t, first.Translator, second.Translator)
}

func TestRealtimeTargetRejectsInvalidRequests(t *testing.T) {
	p := newTestProvider("key", nil, llmclient.Hooks{})
	const translationOnly = "translation sessions on live translate models only"

	tests := []struct {
		name string
		req  *core.RealtimeRequest
		want string
	}{
		{name: "nil request", req: nil, want: "model is required"},
		{name: "blank model", req: &core.RealtimeRequest{Model: "  "}, want: "model is required"},
		{
			name: "call attach",
			req:  &core.RealtimeRequest{Model: liveTranslateModel, CallID: "rtc_1", Intent: core.RealtimeIntentTranslation},
			want: "does not support realtime calls",
		},
		{name: "conversation session", req: &core.RealtimeRequest{Model: liveTranslateModel}, want: translationOnly},
		{
			name: "transcription session",
			req:  &core.RealtimeRequest{Model: liveTranslateModel, Intent: core.RealtimeIntentTranscription},
			want: translationOnly,
		},
		{
			// A Live conversation model accepts a translation setup and then
			// answers as an assistant, so it must not be reached this way.
			name: "live conversation model",
			req:  translationRequest("gemini-3.1-flash-live-preview"),
			want: translationOnly,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target, err := p.RealtimeTarget(context.Background(), tt.req)
			require.Error(t, err)
			assert.Nil(t, target)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestRealtimeTargetRejectsVertexBackend(t *testing.T) {
	p := New(providers.ProviderConfig{
		Backend:  geminiBackendVertex,
		AuthType: geminiAuthTypeServiceKey,
		BaseURL:  "http://localhost:9000/v1/projects/p/locations/l",
	}, providertest.Options(llmclient.Hooks{})).(*Provider)
	// The provider's own configuration error, if any, is not what this test is
	// about: the backend alone rules realtime out.
	p.configErr = nil

	target, err := p.RealtimeTarget(context.Background(), translationRequest(liveTranslateModel))
	require.Error(t, err)
	assert.Nil(t, target)
	assert.Contains(t, err.Error(), "AI Studio backend")
}

func TestSupportsRealtimeIntent(t *testing.T) {
	p := newTestProvider("key", nil, llmclient.Hooks{})
	assert.True(t, p.SupportsRealtimeIntent(core.RealtimeIntentTranslation))
	assert.True(t, p.SupportsRealtimeIntent(" Translation "))
	assert.False(t, p.SupportsRealtimeIntent(core.RealtimeIntentTranscription))
}

// decodeFrames decodes each frame as a JSON object.
func decodeFrames(t *testing.T, frames [][]byte) []map[string]any {
	t.Helper()
	decoded := make([]map[string]any, len(frames))
	for i, frame := range frames {
		require.NoError(t, json.Unmarshal(frame, &decoded[i]), "frame %d: %s", i, frame)
	}
	return decoded
}

// withoutEventID drops the generated event id so an event compares by content.
func withoutEventID(t *testing.T, event map[string]any) map[string]any {
	t.Helper()
	assert.NotEmpty(t, event["event_id"])
	delete(event, "event_id")
	return event
}

func sessionOf(t *testing.T, frame []byte, wantType string) map[string]any {
	t.Helper()
	var event map[string]any
	require.NoError(t, json.Unmarshal(frame, &event))
	require.Equal(t, wantType, event["type"])
	session, ok := event["session"].(map[string]any)
	require.True(t, ok, "event has no session: %s", frame)
	return session
}

func TestLiveTranslatorOpensWithSessionCreated(t *testing.T) {
	// Gemini says nothing until its setup message, so the client's first event
	// comes from the translator, in the OpenAI translation session shape.
	tr := newLiveTranslator(liveTranslateModel)
	frames := tr.Open()
	require.Len(t, frames, 1)

	session := sessionOf(t, frames[0], "session.created")
	assert.Regexp(t, `^sess_[0-9a-f]{32}$`, session["id"])
	delete(session, "id")
	assert.Equal(t, map[string]any{
		"type":  "translation",
		"model": liveTranslateModel,
		"audio": map[string]any{
			"input":  map[string]any{"noise_reduction": nil, "transcription": nil},
			"output": map[string]any{"language": "en"},
		},
		"include": nil,
	}, session)
}

func TestLiveTranslatorSendsSetupWithFirstAudio(t *testing.T) {
	// The target language is fixed by Gemini's setup message but named by the
	// client after connecting, so the setup waits for the first audio and
	// carries the language chosen until then.
	tr := newLiveTranslator(liveTranslateModel)

	upstream, replies := tr.ClientEvent([]byte(`{"type":"session.update","event_id":"ev_1","session":{"audio":{"output":{"language":" pl "}}}}`))
	assert.Empty(t, upstream, "nothing reaches gemini before the first audio")
	require.Len(t, replies, 1)
	session := sessionOf(t, replies[0], "session.updated")
	assert.Equal(t, map[string]any{"language": "pl"}, session["audio"].(map[string]any)["output"])

	upstream, replies = tr.ClientEvent([]byte(`{"type":"session.input_audio_buffer.append","audio":"AAAA"}`))
	assert.Empty(t, replies)
	require.Len(t, upstream, 2)
	sent := decodeFrames(t, upstream)
	assert.Equal(t, map[string]any{
		"setup": map[string]any{
			"model": "models/" + liveTranslateModel,
			"generationConfig": map[string]any{
				"responseModalities": []any{"AUDIO"},
				"translationConfig":  map[string]any{"targetLanguageCode": "pl"},
			},
			"inputAudioTranscription":  map[string]any{},
			"outputAudioTranscription": map[string]any{},
		},
	}, sent[0])
	wantAudio := map[string]any{
		"realtimeInput": map[string]any{
			"audio": map[string]any{"data": "AAAA", "mimeType": "audio/pcm;rate=24000"},
		},
	}
	assert.Equal(t, wantAudio, sent[1])

	// Later audio is forwarded alone; the bare event name is accepted too.
	upstream, replies = tr.ClientEvent([]byte(`{"type":"input_audio_buffer.append","audio":"AAAA"}`))
	assert.Empty(t, replies)
	require.Len(t, upstream, 1)
	assert.Equal(t, wantAudio, decodeFrames(t, upstream)[0])
}

func TestLiveTranslatorLocksLanguageOnceAudioStarted(t *testing.T) {
	tr := newLiveTranslator(liveTranslateModel)
	tr.ClientEvent([]byte(`{"type":"session.update","session":{"audio":{"output":{"language":"pl"}}}}`))
	tr.ClientEvent([]byte(`{"type":"session.input_audio_buffer.append","audio":"AAAA"}`))

	// Naming the language already in effect is not a change.
	upstream, replies := tr.ClientEvent([]byte(`{"type":"session.update","session":{"audio":{"output":{"language":"PL"}}}}`))
	assert.Empty(t, upstream)
	require.Len(t, replies, 1)
	sessionOf(t, replies[0], "session.updated")

	upstream, replies = tr.ClientEvent([]byte(`{"type":"session.update","event_id":"ev_2","session":{"audio":{"output":{"language":"de"}}}}`))
	assert.Empty(t, upstream)
	require.Len(t, replies, 1)
	event := withoutEventID(t, decodeFrames(t, replies)[0])
	errorBody := event["error"].(map[string]any)
	assert.Contains(t, errorBody["message"], "open a new session")
	delete(errorBody, "message")
	assert.Equal(t, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":     "invalid_request_error",
			"code":     "language_locked",
			"param":    "session.audio.output.language",
			"event_id": "ev_2",
		},
	}, event)
}

func TestLiveTranslatorInputTranscription(t *testing.T) {
	// The source transcript is opt-in, as in an OpenAI translation session, and
	// can be switched on and off while audio flows.
	tr := newLiveTranslator(liveTranslateModel)
	const source = `{"serverContent":{"inputTranscription":{"text":"Hello","languageCode":"en"}}}`

	assert.Empty(t, tr.ProviderEvent([]byte(source)), "off by default")

	_, replies := tr.ClientEvent([]byte(`{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gpt-realtime-whisper"}}}}}`))
	require.Len(t, replies, 1)
	session := sessionOf(t, replies[0], "session.updated")
	assert.Equal(t, map[string]any{"model": "gpt-realtime-whisper"},
		session["audio"].(map[string]any)["input"].(map[string]any)["transcription"])

	events := decodeFrames(t, tr.ProviderEvent([]byte(source)))
	require.Len(t, events, 1)
	assert.Equal(t, map[string]any{"type": "session.input_transcript.delta", "delta": "Hello"}, withoutEventID(t, events[0]))

	// An update that does not mention transcription leaves it on.
	tr.ClientEvent([]byte(`{"type":"session.update","session":{"audio":{"output":{"language":"pl"}}}}`))
	assert.Len(t, tr.ProviderEvent([]byte(source)), 1)

	_, replies = tr.ClientEvent([]byte(`{"type":"session.update","session":{"audio":{"input":{"transcription":null}}}}`))
	require.Len(t, replies, 1)
	session = sessionOf(t, replies[0], "session.updated")
	assert.Nil(t, session["audio"].(map[string]any)["input"].(map[string]any)["transcription"])
	assert.Empty(t, tr.ProviderEvent([]byte(source)))
}

func TestLiveTranslatorProviderEvents(t *testing.T) {
	tests := []struct {
		name  string
		frame string
		want  []map[string]any
	}{
		{
			name:  "translated audio",
			frame: `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AAAA"}},{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"BBBB"}}]}}}`,
			want: []map[string]any{
				{"type": "session.output_audio.delta", "delta": "AAAA", "sample_rate": float64(24000), "channels": float64(1), "format": "pcm16"},
				{"type": "session.output_audio.delta", "delta": "BBBB", "sample_rate": float64(24000), "channels": float64(1), "format": "pcm16"},
			},
		},
		{
			name:  "translated transcript",
			frame: `{"serverContent":{"outputTranscription":{"text":" zamówić kawę","languageCode":"pl"}}}`,
			want:  []map[string]any{{"type": "session.output_transcript.delta", "delta": " zamówić kawę"}},
		},
		{name: "transcript without text", frame: `{"serverContent":{"outputTranscription":{"languageCode":"pl"}}}`},
		{name: "setup acknowledgement", frame: `{"setupComplete":{}}`},
		{name: "empty server content", frame: `{"serverContent":{}}`},
		{
			// Usage has no translation event; TestLiveTranslatorAddsUpUsage covers it.
			name:  "usage",
			frame: `{"serverContent":{},"usageMetadata":{"promptTokenCount":25,"responseTokenCount":25,"totalTokenCount":50}}`,
		},
		{name: "session resumption handle", frame: `{"sessionResumptionUpdate":{"newHandle":"abc","resumable":true}}`},
		{name: "going away", frame: `{"goAway":{"timeLeft":"10s"}}`},
		{name: "not json", frame: `not json`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events := decodeFrames(t, newLiveTranslator(liveTranslateModel).ProviderEvent([]byte(tt.frame)))
			require.Len(t, events, len(tt.want))
			for i, event := range events {
				assert.Equal(t, tt.want[i], withoutEventID(t, event))
			}
		})
	}
}

func TestLiveTranslatorCloses(t *testing.T) {
	closed := map[string]any{"type": "session.closed"}

	t.Run("after audio", func(t *testing.T) {
		tr := newLiveTranslator(liveTranslateModel)
		tr.ClientEvent([]byte(`{"type":"session.input_audio_buffer.append","audio":"AAAA"}`))

		upstream, replies := tr.ClientEvent([]byte(`{"type":"session.close"}`))
		require.Len(t, upstream, 1)
		assert.Equal(t, map[string]any{"realtimeInput": map[string]any{"audioStreamEnd": true}}, decodeFrames(t, upstream)[0])
		require.Len(t, replies, 1)
		assert.Equal(t, closed, withoutEventID(t, decodeFrames(t, replies)[0]))

		// A closed session takes no more audio and ends its stream only once.
		upstream, replies = tr.ClientEvent([]byte(`{"type":"session.input_audio_buffer.append","audio":"AAAA","event_id":"ev_late"}`))
		assert.Empty(t, upstream)
		require.Len(t, replies, 1)
		assert.Equal(t, "session_closed", decodeFrames(t, replies)[0]["error"].(map[string]any)["code"])
		upstream, _ = tr.ClientEvent([]byte(`{"type":"session.close"}`))
		assert.Empty(t, upstream)

		// Nor does it take new settings.
		upstream, replies = tr.ClientEvent([]byte(`{"type":"session.update","session":{"audio":{"output":{"language":"pl"}}}}`))
		assert.Empty(t, upstream)
		require.Len(t, replies, 1)
		assert.Equal(t, "session_closed", decodeFrames(t, replies)[0]["error"].(map[string]any)["code"])
	})

	t.Run("before any audio", func(t *testing.T) {
		// Gemini was never set up, so there is no stream to end.
		upstream, replies := newLiveTranslator(liveTranslateModel).ClientEvent([]byte(`{"type":"session.close"}`))
		assert.Empty(t, upstream)
		require.Len(t, replies, 1)
		assert.Equal(t, closed, withoutEventID(t, decodeFrames(t, replies)[0]))
	})
}

func TestLiveTranslatorRejectsBadClientEvents(t *testing.T) {
	tests := []struct {
		name      string
		frame     string
		wantCode  string
		wantParam any
		wantCause any
	}{
		{name: "not json", frame: `not json`, wantCode: "invalid_event"},
		{name: "unknown event", frame: `{"type":"response.create","event_id":"ev_1"}`, wantCode: "invalid_value", wantParam: "type", wantCause: "ev_1"},
		{name: "append without audio", frame: `{"type":"session.input_audio_buffer.append"}`, wantCode: "missing_audio", wantParam: "audio"},
		{name: "session is not an object", frame: `{"type":"session.update","session":"pl"}`, wantCode: "invalid_session", wantParam: "session"},
		{
			name:      "another input sample rate",
			frame:     `{"type":"session.update","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":16000}}}}}`,
			wantCode:  "unsupported_audio_format",
			wantParam: "session.audio",
		},
		{
			name:      "another output format",
			frame:     `{"type":"session.update","session":{"audio":{"output":{"format":{"type":"audio/pcmu"}}}}}`,
			wantCode:  "unsupported_audio_format",
			wantParam: "session.audio",
		},
		{
			name:      "transcription is not an object",
			frame:     `{"type":"session.update","session":{"audio":{"input":{"transcription":"on"}}}}`,
			wantCode:  "invalid_session",
			wantParam: "session.audio.input.transcription",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream, replies := newLiveTranslator(liveTranslateModel).ClientEvent([]byte(tt.frame))
			assert.Empty(t, upstream, "a rejected event must not reach gemini")
			require.Len(t, replies, 1)
			event := decodeFrames(t, replies)[0]
			assert.Equal(t, "error", event["type"])
			errorBody := event["error"].(map[string]any)
			assert.Equal(t, "invalid_request_error", errorBody["type"])
			assert.Equal(t, tt.wantCode, errorBody["code"])
			assert.Equal(t, tt.wantParam, errorBody["param"])
			assert.Equal(t, tt.wantCause, errorBody["event_id"])
			assert.NotEmpty(t, errorBody["message"])
		})
	}
}

func TestLiveTranslatorAcceptsTheSessionFormat(t *testing.T) {
	// A client that restates the only supported format is not refused.
	_, replies := newLiveTranslator(liveTranslateModel).ClientEvent(
		[]byte(`{"type":"session.update","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":24000}}}}}`))
	require.Len(t, replies, 1)
	sessionOf(t, replies[0], "session.updated")
}

func TestListModels_ListsLiveTranslateModels(t *testing.T) {
	// Live models list only the Live API method. The translate ones are served
	// as realtime translation sessions, so they are routable; the conversation
	// ones have no session type in the gateway and stay hidden.
	server, _ := providertest.JSONServer(t, http.StatusOK, `{
		"models": [{
			"name": "models/gemini-3.5-live-translate-preview",
			"displayName": "Gemini 3.5 Live Translate Preview",
			"supportedGenerationMethods": ["bidiGenerateContent"]
		}, {
			"name": "models/gemini-3.1-flash-live-preview",
			"supportedGenerationMethods": ["bidiGenerateContent"]
		}]
	}`)
	provider := newTestProvider("test-api-key", nil, llmclient.Hooks{})
	provider.SetBaseURL(server.URL + "/v1beta/openai")

	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)
	require.Len(t, resp.Data, 1)
	assert.Equal(t, liveTranslateModel, resp.Data[0].ID)
	require.NotNil(t, resp.Data[0].Metadata)
	assert.Equal(t, "Gemini 3.5 Live Translate Preview", resp.Data[0].Metadata.DisplayName)
	assert.Empty(t, resp.Data[0].Metadata.Modes)

	// Realtime sessions need the AI Studio backend, so a Vertex listing does
	// not advertise a model it would refuse.
	provider.backend = geminiBackendVertex
	resp, err = provider.ListModels(context.Background())
	require.NoError(t, err)
	assert.Empty(t, resp.Data)
}

func TestLiveTranslatorAddsUpUsage(t *testing.T) {
	// Gemini reports usage about once a second, each report covering only the
	// audio since the last, so the session's usage is their sum.
	tr := newLiveTranslator(liveTranslateModel)
	assert.Zero(t, tr.Usage())

	const report = `{"serverContent":{},"usageMetadata":{"promptTokenCount":25,"responseTokenCount":50,"totalTokenCount":75,` +
		`"promptTokensDetails":[{"modality":"AUDIO","tokenCount":25}],` +
		`"responseTokensDetails":[{"modality":"AUDIO","tokenCount":40},{"modality":"TEXT","tokenCount":10}]}}`
	assert.Empty(t, tr.ProviderEvent([]byte(report)))
	assert.Empty(t, tr.ProviderEvent([]byte(report)))
	// A report can ride on a message that also carries content.
	events := tr.ProviderEvent([]byte(`{"serverContent":{"outputTranscription":{"text":"kawa"}},"usageMetadata":{"promptTokenCount":5}}`))
	assert.Len(t, events, 1)

	assert.Equal(t, core.RealtimeUsage{
		InputTokens:       55,
		OutputTokens:      100,
		InputAudioTokens:  50,
		OutputAudioTokens: 80,
	}, tr.Usage())
}
