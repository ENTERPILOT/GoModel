package anthropic

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/streaming"
)

const midStreamErrorSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5","usage":{"input_tokens":3,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}

event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}

`

// A stream the upstream closes before the turn finished must not end with
// [DONE]: that is what the completion guard, the response cache and the
// /v1/messages converter take for a complete answer.
func TestStreamConverter_CutOffStreamIsIncomplete(t *testing.T) {
	messageStart, _, _ := strings.Cut(midStreamErrorSSE, "event: content_block_start")
	twoDeltas, _, _ := strings.Cut(midStreamErrorSSE, "event: error")
	twoDeltas += `event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}

`
	stopped := twoDeltas + `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}

`
	tests := []struct {
		name     string
		upstream string
		want     []string
		complete bool
	}{
		{name: "cut right after message_start", upstream: messageStart, want: []string{`"role":"assistant"`}},
		{name: "cut after two text deltas", upstream: twoDeltas, want: []string{`"content":"Hel"`, `"content":"lo"`}},
		{name: "stop_reason without message_stop", upstream: stopped, want: []string{`"finish_reason":"stop"`}, complete: true},
		{name: "stop_reason without trailing newline", upstream: strings.TrimRight(stopped, "\n"), want: []string{`"finish_reason":"stop"`}, complete: true},
		{name: "message_stop", upstream: stopped + "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", complete: true},
		{name: "message_stop without trailing newline", upstream: twoDeltas + "event: message_stop\ndata: {\"type\":\"message_stop\"}", complete: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converter := newStreamConverter(io.NopCloser(strings.NewReader(tt.upstream)), "claude-sonnet-4-5", "anthropic")

			raw, err := io.ReadAll(converter)
			out := string(raw)
			for _, want := range tt.want {
				assert.Contains(t, out, want)
			}
			if tt.complete {
				require.NoError(t, err)
				assert.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"), "stream = %q", out)
			} else {
				require.ErrorIs(t, err, streaming.ErrStreamIncomplete)
				assert.NotContains(t, out, "[DONE]")
				assert.NotContains(t, out, `"finish_reason":"`)
			}
			require.NoError(t, converter.Close())
		})
	}
}

func TestStreamConverter_ErrorEventFailsStream(t *testing.T) {
	converter := newStreamConverter(io.NopCloser(strings.NewReader(midStreamErrorSSE)), "claude-sonnet-4-5", "anthropic")

	raw, err := io.ReadAll(converter)
	require.NoError(t, err)

	out := string(raw)
	assert.Contains(t, out, `"content":"Hel"`)
	assert.Contains(t, out, `"error":{`)
	assert.Contains(t, out, `"message":"Overloaded"`)
	assert.Contains(t, out, `"code":"overloaded_error"`)
	assert.NotContains(t, out, "[DONE]")
	require.NoError(t, converter.Close())
}

func TestResponsesStreamConverter_ErrorEventFailsResponse(t *testing.T) {
	converter := newResponsesStreamConverter(io.NopCloser(strings.NewReader(midStreamErrorSSE)), "claude-sonnet-4-5", "anthropic")

	raw, err := io.ReadAll(converter)
	require.NoError(t, err)

	out := string(raw)
	assert.Contains(t, out, `"delta":"Hel"`)
	assert.Contains(t, out, "event: response.failed")
	assert.Contains(t, out, `"message":"Overloaded"`)
	assert.Contains(t, out, `"code":"overloaded_error"`)
	assert.NotContains(t, out, "response.completed")
	assert.NotContains(t, out, "response.incomplete")

	_, data, found := strings.Cut(out, "event: response.failed\ndata: ")
	require.True(t, found)
	data, _, _ = strings.Cut(data, "\n")
	var failed struct {
		Response struct {
			Output []struct {
				Status  string `json:"status"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
			Usage struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		} `json:"response"`
	}
	require.NoError(t, json.Unmarshal([]byte(data), &failed))
	require.Len(t, failed.Response.Output, 1)
	assert.Equal(t, "incomplete", failed.Response.Output[0].Status)
	require.Len(t, failed.Response.Output[0].Content, 1)
	assert.Equal(t, "Hel", failed.Response.Output[0].Content[0].Text)
	assert.Equal(t, 3, failed.Response.Usage.InputTokens)
	assert.Equal(t, 1, failed.Response.Usage.OutputTokens)
	require.NoError(t, converter.Close())
}
