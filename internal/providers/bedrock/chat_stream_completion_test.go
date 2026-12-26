package bedrock

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/smithy-go/eventstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/streaming"
)

func TestConverseStreamRequiresMessageStop(t *testing.T) {
	type event struct{ name, payload string }
	start := event{"messageStart", `{"role":"assistant"}`}
	delta := event{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"partial"}}`}
	stop := event{"messageStop", `{"stopReason":"end_turn"}`}
	metadata := event{"metadata", `{"usage":{"inputTokens":3,"outputTokens":4,"totalTokens":7},"metrics":{"latencyMs":10}}`}

	for _, tc := range []struct {
		name           string
		events         []event
		wantIncomplete bool
		wantUsage      bool
	}{
		{"mid-turn EOF", []event{start, delta}, true, false},
		{"empty stream", nil, true, false},
		{"completion with usage", []event{start, delta, stop, metadata}, false, true},
		{"completion without metadata", []event{start, delta, stop}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			encoder := eventstream.NewEncoder()
			for _, ev := range tc.events {
				var headers eventstream.Headers
				headers.Set(":message-type", eventstream.StringValue("event"))
				headers.Set(":event-type", eventstream.StringValue(ev.name))
				headers.Set(":content-type", eventstream.StringValue("application/json"))
				require.NoError(t, encoder.Encode(&wire, eventstream.Message{Headers: headers, Payload: []byte(ev.payload)}))
			}
			server, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
				_, _ = w.Write(wire.Bytes())
			})
			p := &Provider{runtime: bedrockruntime.New(bedrockruntime.Options{
				Region: "us-east-1", BaseEndpoint: awssdk.String(server.URL),
				Credentials: credentials.NewStaticCredentialsProvider("id", "secret", ""),
			})}
			t.Run("chat", func(t *testing.T) {
				before := capture.Count()
				stream, err := p.StreamChatCompletion(t.Context(), &core.ChatRequest{
					Model: "test-model", Messages: []core.Message{{Role: "user", Content: "hello"}},
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = stream.Close() })
				data, err := io.ReadAll(stream)
				assert.Equal(t, before+1, capture.Count())
				if tc.wantIncomplete {
					assert.NotContains(t, string(data), "data: [DONE]")
					assert.NotContains(t, string(data), `"finish_reason":"stop"`)
					require.ErrorIs(t, err, streaming.ErrStreamIncomplete)
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				} else {
					require.NoError(t, err)
					assert.Contains(t, string(data), "data: [DONE]")
					assert.Contains(t, string(data), `"finish_reason":"stop"`)
				}
				if len(tc.events) > 0 {
					assert.Contains(t, string(data), `"content":"partial"`)
				}
				if tc.wantUsage {
					assert.Contains(t, string(data), `"total_tokens":7`)
				}
			})
			t.Run("responses", func(t *testing.T) {
				before := capture.Count()
				stream, err := p.StreamResponses(t.Context(), &core.ResponsesRequest{Model: "test-model", Input: "hello"})
				require.NoError(t, err)
				t.Cleanup(func() { _ = stream.Close() })
				data, err := io.ReadAll(stream)
				assert.Equal(t, before+1, capture.Count())
				if tc.wantIncomplete {
					assert.Contains(t, string(data), `"type":"response.incomplete"`)
					assert.NotContains(t, string(data), `"type":"response.completed"`)
					require.ErrorIs(t, err, streaming.ErrStreamIncomplete)
				} else {
					require.NoError(t, err)
					assert.Contains(t, string(data), `"type":"response.completed"`)
				}
				if len(tc.events) > 0 {
					assert.Contains(t, string(data), `"text":"partial"`)
				}
				if tc.wantUsage {
					assert.Contains(t, string(data), `"total_tokens":7`)
				}
			})
		})
	}
}
