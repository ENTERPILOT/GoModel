package server

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/cache"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/responsecache"
)

type countingCacheStore struct {
	*cache.MapStore
	sets atomic.Int32
}

func (s *countingCacheStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	s.sets.Add(1)
	return s.MapStore.Set(ctx, key, value, ttl)
}

// anthropicBackedProvider streams chat from the real Anthropic adapter. Its
// provider type stays the mock's, so /v1/messages takes the translated route.
type anthropicBackedProvider struct {
	mockProvider
	adapter core.Provider
}

func (p *anthropicBackedProvider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	return p.adapter.StreamChatCompletion(ctx, req)
}

func TestAnthropicCutOffStream_IsNotReportedAsComplete(t *testing.T) {
	const (
		messageStart = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","usage":{"input_tokens":3,"output_tokens":1}}}

`
		twoDeltas = messageStart + `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}

`
		chatBody     = `{"model":"claude-sonnet-4-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		messagesBody = `{"model":"claude-sonnet-4-5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	)
	chat := func(h *Handler) echo.HandlerFunc { return h.ChatCompletion }
	messages := func(h *Handler) echo.HandlerFunc { return h.Messages }
	chatError := `"code":"stream_incomplete"`
	messagesError := `event: error` + "\n" + `data: {"error":{"message":"provider stream ended before completion","type":"api_error"},"type":"error"}`

	tests := []struct {
		name     string
		path     string
		body     string
		route    func(*Handler) echo.HandlerFunc
		upstream string
		want     []string
		notWant  []string
	}{
		{"chat cut after two text deltas", "/v1/chat/completions", chatBody, chat, twoDeltas,
			[]string{`"content":"Hel"`, `"content":"lo"`, chatError}, []string{"[DONE]", `"finish_reason":"`}},
		{"chat cut right after message_start", "/v1/chat/completions", chatBody, chat, messageStart,
			[]string{chatError}, []string{"[DONE]", `"finish_reason":"`}},
		{"messages cut after two text deltas", "/v1/messages", messagesBody, messages, twoDeltas,
			[]string{`"text":"Hel"`, `"text":"lo"`, messagesError}, []string{"end_turn", "message_stop", "message_delta"}},
		{"messages cut right after message_start", "/v1/messages", messagesBody, messages, messageStart,
			[]string{messagesError}, []string{"end_turn", "message_stop", "message_delta"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream, _ := providertest.SSEServer(t, tt.upstream)
			provider := &anthropicBackedProvider{
				supportedModels: []string{"claude-sonnet-4-5"},
				adapter:         anthropic.New(providers.ProviderConfig{APIKey: "k", BaseURL: upstream.URL}, providertest.Options(llmclient.Hooks{})),
			}
			logger := &capturingRequestLogger{config: requestlog.Config{Enabled: true}}
			store := &countingCacheStore{MapStore: cache.NewMapStore()}
			t.Cleanup(func() { _ = store.Close() })
			mw := responsecache.NewResponseCacheMiddlewareWithStore(store, time.Hour)
			handler := NewHandler(provider, logger, nil, nil)
			handler.responseCache = mw
			c, rec := echotest.Post(t, tt.path, tt.body,
				echotest.WithValue(string(requestlog.LogEntryKey), &requestlog.LogEntry{Data: &requestlog.LogData{}}))

			require.NoError(t, tt.route(handler)(c))
			require.NoError(t, mw.Close())

			out := rec.Body.String()
			for _, want := range tt.want {
				assert.Contains(t, out, want)
			}
			for _, notWant := range tt.notWant {
				assert.NotContains(t, out, notWant)
			}
			assert.Zero(t, store.sets.Load(), "cut-off stream must not be written to the response cache")
			require.Len(t, logger.entries, 1)
			assert.Equal(t, "stream_error", logger.entries[0].ErrorType)
			assert.Equal(t, "provider stream ended before completion: unexpected EOF", logger.entries[0].Data.ErrorMessage)
		})
	}
}
