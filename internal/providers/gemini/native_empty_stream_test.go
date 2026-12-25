package gemini

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/streaming"
)

func TestNativeStreamRequiresCandidate(t *testing.T) {
	const usageEvent = "data: {\"usageMetadata\":{\"promptTokenCount\":7,\"totalTokenCount\":7}}\n\n"
	const completedEvent = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hello\"}]},\"finishReason\":\"STOP\"}]}\n\n"
	tests := []struct {
		name       string
		body       string
		complete   bool
		usage      bool
		earlyError bool
	}{
		{name: "empty HTTP 200", earlyError: true},
		{name: "comment only", body: ": heartbeat\n\n", earlyError: true},
		{name: "metadata only", body: "data: {\"responseId\":\"test\"}\n\n"},
		{name: "usage only", body: usageEvent, usage: true},
		{name: "completed candidate then usage", body: completedEvent + usageEvent, complete: true, usage: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := providertest.SSEServer(t, tt.body)
			p := newNativeTestProvider(t, server)
			stream, err := p.StreamChatCompletion(context.Background(), &core.ChatRequest{
				Model:         "gemini-2.5-pro",
				Messages:      []core.Message{{Role: "user", Content: "hello"}},
				StreamOptions: &core.StreamOptions{IncludeUsage: true},
			})
			assert.Equal(t, 1, capture.Count())
			assert.Contains(t, capture.Last(t).Path, ":streamGenerateContent")
			if tt.earlyError {
				var gatewayErr *core.GatewayError
				require.ErrorAs(t, err, &gatewayErr)
				assert.Equal(t, http.StatusBadGateway, gatewayErr.StatusCode)
				assert.Nil(t, stream)
				return
			}
			require.NoError(t, err)
			defer stream.Close()

			body, err := io.ReadAll(stream)
			if tt.usage {
				assert.Contains(t, string(body), `"prompt_tokens":7`)
			}
			if tt.complete {
				require.NoError(t, err)
				assert.Contains(t, string(body), `"finish_reason":"stop"`)
				assert.Contains(t, string(body), "data: [DONE]")
			} else {
				require.ErrorIs(t, err, streaming.ErrStreamIncomplete)
				assert.NotContains(t, string(body), "data: [DONE]")
			}
		})
	}
}
