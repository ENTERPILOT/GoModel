package server

import (
	"context"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/realtime"
	"github.com/enterpilot/gomodel/internal/usage"
)

// nativeProtocolTranslator stands in for a provider with its own websocket
// protocol: audio appends become a native chunk message, and the native chunk
// comes back as a completed transcript without usage.
type nativeProtocolTranslator struct{}

func (nativeProtocolTranslator) ClientEvent([]byte) (upstream, replies [][]byte) {
	return [][]byte{[]byte(`{"message_type":"chunk"}`)}, nil
}

func (nativeProtocolTranslator) ProviderEvent(frame []byte) [][]byte {
	// Only the translated chunk earns a transcript, so a client frame that
	// reached the upstream untranslated fails the test.
	if string(frame) != `{"message_type":"chunk"}` {
		return [][]byte{[]byte(`{"type":"error"}`)}
	}
	return [][]byte{[]byte(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"Hello there."}`)}
}

func TestRealtimeTranslatedSessionRecordsAudioDuration(t *testing.T) {
	// A provider behind a translator reports no usage in the OpenAI schema, so
	// its session is billed from the audio the client streamed. The meter reads
	// the client's own events, before translation turns them into the provider's
	// protocol, and the translated transcript — which carries no usage — must
	// not count as a report that suppresses it.
	upstream := newEchoingRealtimeUpstream(t)
	defer upstream.Close()

	mock := &realtimeWebRTCMock{
		mockProvider: &mockProvider{supportedModels: []string{"scribe_v2_realtime"}},
		realtimeTarget: &core.RealtimeTarget{
			URL:             "ws" + strings.TrimPrefix(upstream.URL, "http"),
			MeterInputAudio: true,
			Translator:      nativeProtocolTranslator{},
		},
	}
	usageLogger := &usageCaptureLogger{config: usage.Config{Enabled: true}}
	handler := newRealtimeTestHandler(mock, usageLogger)

	e := echo.New()
	e.GET("/v1/realtime", handler.Realtime)
	gateway := httptest.NewServer(e)
	defer gateway.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/realtime?model=scribe_v2_realtime", nil)
	require.NoError(t, err)
	client.SetReadLimit(realtime.MaxFrameBytes)

	frame := realtimeAudioFrame(t, 1)
	for range 2 {
		require.NoError(t, client.Write(ctx, websocket.MessageText, frame))
		// The upstream echoes the native chunk, and the client receives it
		// translated back: proof the frame passed the meter and both directions
		// of the translator.
		_, reply, err := client.Read(ctx)
		require.NoError(t, err)
		assert.JSONEq(t, `{"type":"conversation.item.input_audio_transcription.completed","transcript":"Hello there."}`, string(reply))
	}
	_ = client.Close(websocket.StatusNormalClosure, "done")

	entries := waitForUsageEntries(t, usageLogger, 1)
	entry := entries[0]
	assert.Equal(t, "/v1/realtime", entry.Endpoint)
	assert.Equal(t, "scribe_v2_realtime", entry.Model)

	seconds, ok := entry.RawData["audio_seconds"].(float64)
	require.True(t, ok, "raw data = %v, want metered audio seconds", entry.RawData)
	assert.LessOrEqual(t, math.Abs(seconds-2), 1e-9, "audio seconds = %v, want 2", seconds)
}

// usageReportingTranslator is a nativeProtocolTranslator whose provider reports
// token usage in its own protocol.
type usageReportingTranslator struct {
	nativeProtocolTranslator
	usage core.RealtimeUsage
}

func (t usageReportingTranslator) Usage() core.RealtimeUsage { return t.usage }

func TestRealtimeTranslatedSessionRecordsTranslatorUsage(t *testing.T) {
	// A provider that reports usage in its own protocol never shows it to the
	// usage tap, so its translator adds it up and the session is billed from
	// that once it ends. The audio meter is only a fallback and must not bill
	// the same session a second time.
	upstream := newEchoingRealtimeUpstream(t)
	defer upstream.Close()

	mock := &realtimeWebRTCMock{
		mockProvider: &mockProvider{supportedModels: []string{"gemini-3.5-live-translate-preview"}},
		realtimeTarget: &core.RealtimeTarget{
			URL:             "ws" + strings.TrimPrefix(upstream.URL, "http"),
			MeterInputAudio: true,
			Translator: usageReportingTranslator{usage: core.RealtimeUsage{
				InputTokens: 50, OutputTokens: 75, InputAudioTokens: 50, OutputAudioTokens: 60,
			}},
		},
	}
	usageLogger := &usageCaptureLogger{config: usage.Config{Enabled: true}}
	handler := newRealtimeTestHandler(mock, usageLogger)

	e := echo.New()
	e.GET("/v1/realtime/translations", handler.RealtimeTranslations)
	gateway := httptest.NewServer(e)
	defer gateway.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/realtime/translations?model=gemini-3.5-live-translate-preview", nil)
	require.NoError(t, err)
	require.NoError(t, client.Write(ctx, websocket.MessageText, realtimeAudioFrame(t, 1)))
	_, _, err = client.Read(ctx)
	require.NoError(t, err)
	_ = client.Close(websocket.StatusNormalClosure, "done")

	entries := waitForUsageEntries(t, usageLogger, 1)
	// Give a second, metered entry the chance to show up before ruling it out.
	assert.Never(t, func() bool { return len(usageLogger.Entries()) > 1 }, 50*time.Millisecond, 10*time.Millisecond)

	entry := entries[0]
	assert.Equal(t, "/v1/realtime/translations", entry.Endpoint)
	assert.Equal(t, "gemini-3.5-live-translate-preview", entry.Model)
	assert.Equal(t, 50, entry.InputTokens)
	assert.Equal(t, 75, entry.OutputTokens)
	assert.Equal(t, 125, entry.TotalTokens)
	assert.Equal(t, map[string]any{
		"prompt_audio_tokens":     50,
		"completion_audio_tokens": 60,
		"completion_text_tokens":  15,
	}, entry.RawData)
}
