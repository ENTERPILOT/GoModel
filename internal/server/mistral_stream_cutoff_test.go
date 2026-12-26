package server

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/mistral"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/streaming"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMistralCutOffStreamDoesNotSignalCompletion(t *testing.T) {
	const body = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"kept\"}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"pending\"}]},\"finish_reason\":\"stop\"}]}"
	upstream, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// The HTTP body ends early, before the SSE event boundary.
			w.Header().Set("Content-Length", strconv.Itoa(len(body)+128))
			_, _ = io.WriteString(w, body)
		},
	})
	opts := providertest.Options(llmclient.Hooks{})
	opts.HTTPClient = upstream.Client()
	adapter := mistral.New(providers.ProviderConfig{APIKey: "test", BaseURL: upstream.URL}, opts)
	stream, err := adapter.StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model: "mistral-large-4-0", Messages: []core.Message{{Role: "user", Content: "hello"}}, Stream: true,
	})
	require.NoError(t, err)
	guarded := guardStreamCompletion("/v1/chat/completions", stream)
	defer func() { require.NoError(t, guarded.Close()) }()
	b, err := io.ReadAll(guarded)
	require.ErrorIs(t, err, streaming.ErrStreamIncomplete)
	assert.Contains(t, string(b), "\"content\":\"kept\"")
	assert.Contains(t, string(b), "\"code\":\"stream_incomplete\"")
	assert.NotContains(t, string(b), "pending")
	assert.NotContains(t, string(b), "\"finish_reason\":\"stop\"")
	assert.NotContains(t, string(b), "[DONE]")
	assert.Equal(t, "mistral-large-4-0", capture.Last(t).JSON(t)["model"])
}
