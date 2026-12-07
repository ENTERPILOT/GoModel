package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/usage"
)

// A provider reports a stream's usage in its last event. When the client
// leaves before that, the stream is closed unread and nothing is recorded,
// unless usage.stream_disconnect_grace lets the handler read on.
func TestStreamingUsageAfterClientDisconnect(t *testing.T) {
	const stream = "data: {\"id\":\"chatcmpl-gone\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-gone\",\"model\":\"gpt-4o\",\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\n" +
		"data: [DONE]\n\n"

	tests := []struct {
		name       string
		grace      time.Duration
		workflow   *core.Workflow
		wantTokens []int
	}{
		{name: "without a grace the stream is closed unread"},
		{name: "with a grace the rest of the stream is read for its usage", grace: time.Minute, wantTokens: []int{6}},
		{
			name:  "a workflow without usage has nothing to read on for",
			grace: time.Minute,
			workflow: &core.Workflow{Policy: &core.ResolvedWorkflowPolicy{
				VersionID: "workflow-usage-off",
				Features:  core.WorkflowFeatures{RequestLogs: true},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := echotest.Post(t, "/v1/chat/completions", nil, echotest.WithResponseWriter(func(w http.ResponseWriter) http.ResponseWriter {
				return goneClientWriter{brokenClientWriter{ResponseWriter: w}}
			}))
			ctx, cancel := context.WithCancel(c.Request().Context())
			cancel()
			c.SetRequest(c.Request().WithContext(ctx))
			logger := &usageCaptureLogger{config: usage.Config{Enabled: true, StreamDisconnectGrace: tt.grace}}
			handler := NewHandler(&mockProvider{}, nil, logger, nil)
			source := strings.NewReader(stream)

			// One byte per read: the first write to the client fails long
			// before the usage event has been read.
			err := handler.translatedInference().handleStreamingReadCloser(
				c, tt.workflow, gateway.ExecutionMeta{Model: "gpt-4o", ProviderType: "openai", ProviderName: "primary-openai"},
				io.NopCloser(iotest.OneByteReader(source)), nil, nil,
			)

			require.NoError(t, err)
			tokens := make([]int, 0, 1)
			for _, entry := range logger.Entries() {
				tokens = append(tokens, entry.TotalTokens)
			}
			assert.ElementsMatch(t, tt.wantTokens, tokens)
			assert.Equal(t, len(tt.wantTokens) == 0, source.Len() > 0, "unread bytes left in the provider stream: %d", source.Len())
		})
	}
}

// goneClientWriter is a flushable brokenClientWriter, as a streaming response
// needs.
type goneClientWriter struct {
	brokenClientWriter
}

func (goneClientWriter) Flush() {}
