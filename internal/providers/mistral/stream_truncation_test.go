package mistral

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMistralIncompleteHTTPEvent(t *testing.T) {
	const first = "data: {\"id\":\"cmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"kept\"}]}}]}\n\n"
	const pendingText = "data: {\"id\":\"cmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"pending\"}]}}]}"
	const pendingFinish = "data: {\"id\":\"cmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"pending\"}]},\"finish_reason\":\"stop\"}]}"
	tests := []struct {
		name, tail                       string
		short, wantPending, wantComplete bool
	}{
		{"broken text", pendingText, true, false, false},
		{"broken finish", pendingFinish, true, false, false},
		{"broken finish after line ending", pendingFinish + "\n", true, false, false},
		{"framed finish before failure", pendingFinish + "\n\n", true, true, true},
		{"clean trailing finish", pendingFinish, false, true, true},
		{"clean framed finish", pendingFinish + "\n\n", false, true, true},
	}
	for _, tt := range tests {
		for _, responses := range []bool{false, true} {
			name := tt.name + "/chat"
			if responses {
				name = tt.name + "/responses"
			}
			t.Run(name, func(t *testing.T) {
				body := first + tt.tail
				server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
					"/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "text/event-stream")
						length := len(body)
						if tt.short {
							length += 128
						}
						w.Header().Set("Content-Length", strconv.Itoa(length))
						_, _ = io.WriteString(w, body)
					},
				})
				provider := newTestProvider(server)
				var stream io.ReadCloser
				var err error
				if responses {
					stream, err = provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "mistral-large-4-0", Input: "hello", Stream: true})
				} else {
					stream, err = provider.StreamChatCompletion(context.Background(), &core.ChatRequest{Model: "mistral-large-4-0", Messages: []core.Message{{Role: "user", Content: "hello"}}, Stream: true})
				}
				require.NoError(t, err)
				defer func() { require.NoError(t, stream.Close()) }()
				b, err := io.ReadAll(stream)
				if tt.short {
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, 1, capture.Count())
				assert.Equal(t, "mistral-large-4-0", capture.Last(t).JSON(t)["model"])
				assert.Contains(t, string(b), "kept")
				if tt.wantPending {
					assert.Contains(t, string(b), "pending")
				} else {
					assert.NotContains(t, string(b), "pending")
				}
				if responses {
					if tt.wantComplete {
						assert.Contains(t, string(b), "event: response.completed\n")
					} else {
						assert.Contains(t, string(b), "event: response.incomplete\n")
						assert.NotContains(t, string(b), "event: response.completed\n")
					}
				} else if !tt.wantPending {
					assert.NotContains(t, string(b), "\"finish_reason\":\"stop\"")
				}
			})
		}
	}
}
