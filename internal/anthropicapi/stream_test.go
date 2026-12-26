package anthropicapi

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/streaming"
)

// drainConverter runs the SSE converter over chatStream and returns the parsed
// sequence of emitted Anthropic events (the decoded data: payloads).
func drainConverter(t *testing.T, chatStream string) []map[string]any {
	t.Helper()
	conv := NewStreamConverter(io.NopCloser(strings.NewReader(chatStream)), "fallback-model", 0)
	defer conv.Close() //nolint:errcheck

	out, err := io.ReadAll(conv)
	require.NoError(t, err)
	return converterEvents(t, string(out))
}

func drainConverterWithError(t *testing.T, chatStream string) []map[string]any {
	t.Helper()
	conv := NewStreamConverter(io.NopCloser(strings.NewReader(chatStream)), "fallback-model", 0)
	defer conv.Close() //nolint:errcheck

	out, err := io.ReadAll(conv)
	require.Error(t, err)
	require.ErrorIs(t, err, streaming.ErrStreamIncomplete)
	return converterEvents(t, string(out))
}

func converterEvents(t *testing.T, out string) []map[string]any {
	t.Helper()

	var events []map[string]any
	for block := range strings.SplitSeq(out, "\n\n") {
		for line := range strings.SplitSeq(block, "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var payload map[string]any
			err := json.Unmarshal([]byte(data), &payload)
			require.NoError(t, err, "unmarshal event %q: %v", data, err)

			events = append(events, payload)
		}
	}
	return events
}

func eventTypes(events []map[string]any) []string {
	types := make([]string, len(events))
	for i, e := range events {
		types[i], _ = e["type"].(string)
	}
	return types
}

func TestStreamConverterText(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)
	want := []string{
		"message_start", "content_block_start",
		"content_block_delta", "content_block_delta",
		"content_block_stop", "message_delta", "message_stop",
	}
	got := eventTypes(events)
	require.Equal(t, want, got)

	start := events[0]["message"].(map[string]any)
	assert.Equal(t, "msg_chatcmpl-1", start["id"])
	assert.Equal(t, "gpt", start["model"], "message_start = %+v", start)

	// content_block_delta payloads carry the text deltas.
	d0 := events[2]["delta"].(map[string]any)
	d1 := events[3]["delta"].(map[string]any)
	assert.Equal(t, "text_delta", d0["type"])
	assert.Equal(t, "Hel", d0["text"])
	assert.Equal(t, "lo", d1["text"], "text deltas = %v / %v", d0, d1)

	delta := events[5]
	assert.Equal(t, "end_turn", delta["delta"].(map[string]any)["stop_reason"], "message_delta stop_reason = %+v", delta["delta"])

	usage := delta["usage"].(map[string]any)
	assert.Equal(t, float64(5), usage["input_tokens"])
	assert.Equal(t, float64(2), usage["output_tokens"], "message_delta usage = %+v", usage)
}

func TestStreamConverterToolCall(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-2","model":"gpt","choices":[{"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":""},"extra_content":{"google":{"thought_signature":"sig"}}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"},"extra_content":null}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"paris\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":8,"completion_tokens":4}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)
	want := []string{
		"message_start", "content_block_start",
		"content_block_delta", "content_block_delta",
		"content_block_stop", "message_delta", "message_stop",
	}
	got := eventTypes(events)
	require.Equal(t, want, got)

	block := events[1]["content_block"].(map[string]any)
	assert.Equal(t, "tool_use", block["type"])
	assert.Equal(t, "call_1", block["id"])
	assert.Equal(t, "get_weather", block["name"], "tool_use content_block = %+v", block)

	extra, _ := json.Marshal(block["extra_content"])
	assert.Equal(t, `{"google":{"thought_signature":"sig"}}`, string(extra), "tool_use extra_content = %s", extra)

	args := events[2]["delta"].(map[string]any)
	assert.Equal(t, "input_json_delta", args["type"])
	assert.Equal(t, `{"city":`, args["partial_json"], "input_json_delta = %+v", args)
	assert.Equal(t, "tool_use", events[5]["delta"].(map[string]any)["stop_reason"], "message_delta = %+v", events[5]["delta"])
}

func TestStreamConverterTruncatedToolCallStopReason(t *testing.T) {
	for finish, want := range map[string]string{"length": "max_tokens", "content_filter": "refusal"} {
		t.Run(finish, func(t *testing.T) {
			chatStream := strings.Join([]string{
				`data: {"id":"chatcmpl-3","model":"gpt","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"` + finish + `"}]}`,
				`data: [DONE]`,
				"",
			}, "\n\n")

			events := drainConverter(t, chatStream)
			require.Contains(t, eventTypes(events), "content_block_start")
			delta := events[len(events)-2]["delta"].(map[string]any)
			assert.Equal(t, want, delta["stop_reason"])
		})
	}
}

// closeTracker records whether Close was called on the underlying stream.
type closeTracker struct {
	io.Reader
	closed bool
}

func (c *closeTracker) Close() error {
	c.closed = true
	return nil
}

// TestStreamConverterCloseClosesUnderlying guards a regression where Read
// marked the converter closed on EOF, making the deferred Close a no-op that
// skipped the underlying stream — which suppressed request log/usage OnStreamClose
// and leaked the provider connection.
func TestStreamConverterCloseClosesUnderlying(t *testing.T) {
	body := &closeTracker{Reader: strings.NewReader("data: [DONE]\n\n")}
	conv := NewStreamConverter(body, "m", 0)
	_, err := io.ReadAll(conv)
	require.NoError(t, err)
	err = conv.Close()
	require.NoError(t, err)
	require.True(t, body.closed)
}

func TestStreamConverterEmptyStream(t *testing.T) {
	// Even with no chunks the converter must emit a well-formed envelope.
	events := drainConverter(t, "data: [DONE]\n\n")
	got := eventTypes(events)
	want := []string{"message_start", "message_delta", "message_stop"}
	require.Equal(t, want, got)
}

// failingReader serves body, then fails with err instead of io.EOF.
type failingReader struct {
	body *strings.Reader
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.body.Len() > 0 {
		return r.body.Read(p)
	}
	return 0, r.err
}

func TestStreamConverterStoppedEarlyEndsWithErrorEvent(t *testing.T) {
	partial := strings.Join([]string{
		`data: {"id":"chatcmpl-9","model":"gpt","choices":[{"delta":{"content":"one"},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"ci"}}]}}]}`,
		"",
	}, "\n\n")
	tests := []struct {
		name    string
		readErr error
		wantErr error
	}{
		{name: "EOF before finish", readErr: io.EOF, wantErr: io.ErrUnexpectedEOF},
		{name: "connection reset", readErr: io.ErrClosedPipe, wantErr: io.ErrClosedPipe},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &failingReader{body: strings.NewReader(partial), err: tt.readErr}
			conv := NewStreamConverter(io.NopCloser(body), "m", 0)
			out, err := io.ReadAll(conv)
			require.ErrorIs(t, err, tt.wantErr)

			stream := string(out)
			assert.NotContains(t, stream, "message_stop")
			require.True(t, strings.HasSuffix(stream, "event: error\ndata: {\"error\":{\"message\":\"provider stream ended before completion\",\"type\":\"api_error\"},\"type\":\"error\"}\n\n"), "stream = %q", stream)
		})
	}
}

func TestStreamConverterFinishWithoutDoneEndsCleanly(t *testing.T) {
	chatStream := `data: {"id":"chatcmpl-2","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n"
	got := eventTypes(drainConverter(t, chatStream))
	assert.Equal(t, "message_stop", got[len(got)-1])
}

func TestStreamConverterFinishedTurnSurvivesTrailingReadError(t *testing.T) {
	finished := `data: {"id":"chatcmpl-3","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n"
	body := &failingReader{body: strings.NewReader(finished), err: io.ErrClosedPipe}
	conv := NewStreamConverter(io.NopCloser(body), "m", 0)

	out, err := io.ReadAll(conv)
	require.NoError(t, err)
	assert.Contains(t, string(out), "event: message_stop")
	assert.NotContains(t, string(out), "event: error")
}

func TestStreamConverterStopSequence(t *testing.T) {
	// The anthropic provider carries a natively-reported stop sequence as a
	// delta extension field; the converter must surface it per the Anthropic
	// contract instead of collapsing to end_turn.
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-3","model":"claude","choices":[{"delta":{"content":"1 2 3 "},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"stop_sequence":"7"},"finish_reason":"stop"}],"usage":{"prompt_tokens":6,"completion_tokens":3}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)
	final := events[len(events)-2]
	require.Equal(t, "message_delta", final["type"])

	delta := final["delta"].(map[string]any)
	assert.Equal(t, "stop_sequence", delta["stop_reason"])
	assert.Equal(t, "7", delta["stop_sequence"], "message_delta delta = %+v, want stop_reason=stop_sequence stop_sequence=7", delta)
}

func TestStreamConverterMessageStartInputEstimate(t *testing.T) {
	// message_start reports the heuristic input estimate (the upstream only
	// delivers usage in its final chunk); message_delta stays authoritative.
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-4","model":"gpt","choices":[{"delta":{"content":"hi"},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":1}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	conv := NewStreamConverter(io.NopCloser(strings.NewReader(chatStream)), "m", 42)
	defer conv.Close() //nolint:errcheck
	out, err := io.ReadAll(conv)
	require.NoError(t, err)

	var start, delta map[string]any
	for block := range strings.SplitSeq(string(out), "\n\n") {
		for line := range strings.SplitSeq(block, "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var payload map[string]any
			err := json.Unmarshal([]byte(data), &payload)
			require.NoError(t, err, "unmarshal %q: %v", data, err)

			switch payload["type"] {
			case "message_start":
				start = payload
			case "message_delta":
				delta = payload
			}
		}
	}

	usage := start["message"].(map[string]any)["usage"].(map[string]any)
	assert.Equal(t, float64(42), usage["input_tokens"], "message_start usage = %+v, want input_tokens=42", usage)

	finalUsage := delta["usage"].(map[string]any)
	assert.Equal(t, float64(11), finalUsage["input_tokens"])
	assert.Equal(t, float64(1), finalUsage["output_tokens"], "message_delta usage = %+v, want real 11/1", finalUsage)
}

// TestStreamConverterThinkingSignature pins the streaming half of the thinking
// round trip: a client that assembles the SSE events into an assistant turn
// must end up with a signature on the thinking block, or its next request is
// rejected by Anthropic.
func TestStreamConverterThinkingSignature(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Let me "},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"think."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"extra_content":{"anthropic":{"thinking_blocks":[{"type":"thinking","thinking":"Let me think.","signature":"sig-1"}]}}},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"Done."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)
	got := eventTypes(events)
	want := []string{
		"message_start",
		"content_block_start", "content_block_delta", "content_block_delta", "content_block_delta", "content_block_stop",
		"content_block_start", "content_block_delta", "content_block_stop",
		"message_delta", "message_stop",
	}
	require.Equal(t, want, got)

	signature := events[4]["delta"].(map[string]any)
	require.Equal(t, "signature_delta", signature["type"])
	require.Equal(t, "sig-1", signature["signature"], "event 4 delta = %v, want a signature_delta carrying sig-1", signature)
	idx, _ := events[4]["index"].(float64)
	assert.Equal(t, 0, int(idx), "signature_delta index = %v, want the open thinking block (0)", events[4]["index"])

	for _, event := range events {
		_, ok := event["extra_content"]
		assert.False(t, ok, "event %v leaks the gateway's extra_content member", event["type"])
	}
}

// A provider that reasons without signing its output (DeepSeek, Fireworks, …)
// still has to produce a schema-valid thinking block: Anthropic opens one with
// "signature": "" and the gateway must do the same, so a strictly typed client
// can accumulate the stream. No signature_delta follows, because there is no
// signature to report.
func TestStreamConverterUnsignedThinkingCarriesEmptySignature(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"deepseek-flash","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Let me think."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"Done."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)
	block := events[1]["content_block"].(map[string]any)
	require.Equal(t, "content_block_start", events[1]["type"])
	require.Equal(t, "thinking", block["type"], "event 1 = %v, want a thinking content_block_start", events[1])

	signature, ok := block["signature"]
	require.True(t, ok)
	require.Empty(t, signature)

	for _, event := range events {
		if delta, ok := event["delta"].(map[string]any); ok {
			require.NotEqual(t, "signature_delta", delta["type"], "unsigned reasoning emitted %v", delta)
		}
	}
}

// A redacted thinking block has no deltas of its own: it arrives whole, and
// the converter must open and close a content block for it so the client can
// replay the opaque payload.
func TestStreamConverterRedactedThinking(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"extra_content":{"anthropic":{"thinking_blocks":[{"type":"redacted_thinking","data":"opaque"}]}}},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"Done."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)
	block := events[1]["content_block"].(map[string]any)
	require.Equal(t, "content_block_start", events[1]["type"])
	require.Equal(t, "redacted_thinking", block["type"])
	require.Equal(t, "opaque", block["data"], "event 1 = %v, want a redacted_thinking block carrying the opaque data", events[1])
	require.Equal(t, "content_block_stop", events[2]["type"])
}

// The cumulative extra_content a chunk carries must not re-emit signatures the
// converter already wrote: only blocks it has not seen yet produce events.
func TestStreamConverterThinkingSignatureNotRepeated(t *testing.T) {
	first := `{"type":"thinking","thinking":"a","signature":"sig-a"}`
	second := `{"type":"thinking","thinking":"b","signature":"sig-b"}`
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"a"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"extra_content":{"anthropic":{"thinking_blocks":[` + first + `]}}},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"b"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"extra_content":{"anthropic":{"thinking_blocks":[` + first + `,` + second + `]}}},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	signatures := []string{}
	for _, event := range drainConverter(t, chatStream) {
		delta, ok := event["delta"].(map[string]any)
		if !ok || delta["type"] != "signature_delta" {
			continue
		}
		signatures = append(signatures, delta["signature"].(string))
	}
	require.Equal(t, "sig-a,sig-b", strings.Join(signatures, ","), "signature deltas = %v, want each block signed exactly once", signatures)
}

// Interleaved thinking puts text between two thinking blocks. The second
// block's signature must land in the second thinking block, not the first,
// and the text block in between must be closed before it opens.
func TestStreamConverterThinkingBlocksAroundText(t *testing.T) {
	first := `{"type":"thinking","thinking":"a","signature":"sig-a"}`
	second := `{"type":"thinking","thinking":"b","signature":"sig-b"}`
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"a"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"extra_content":{"anthropic":{"thinking_blocks":[` + first + `]}}},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"mid"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"b"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"extra_content":{"anthropic":{"thinking_blocks":[` + first + `,` + second + `]}}},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	var got []string
	for _, event := range drainConverter(t, chatStream) {
		switch event["type"] {
		case "content_block_start":
			got = append(got, "start:"+event["content_block"].(map[string]any)["type"].(string))
		case "content_block_delta":
			delta := event["delta"].(map[string]any)
			entry := "delta:" + delta["type"].(string)
			if sig, ok := delta["signature"].(string); ok {
				entry += ":" + sig
			}
			got = append(got, entry)
		case "content_block_stop":
			got = append(got, "stop")
		}
	}
	want := []string{
		"start:thinking", "delta:thinking_delta", "delta:signature_delta:sig-a", "stop",
		"start:text", "delta:text_delta", "stop",
		"start:thinking", "delta:thinking_delta", "delta:signature_delta:sig-b", "stop",
	}
	require.Equal(t, strings.Join(want, "\n"), strings.Join(got, "\n"))
}

// Reasoning that arrives while a tool_use block is still streaming its
// arguments must not open a block of its own: Anthropic streams one content
// block at a time, and closing the tool_use block early would leave the
// remaining argument deltas on a stopped block index.
func TestStreamConverterReasoningDuringToolArguments(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"ci"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Wait."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ty\":\"Paris\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)

	// No delta may land on a block that is not open: the argument deltas
	// that follow the reasoning must still find the tool_use block open.
	open := make(map[int]bool)
	toolSeen := false
	for _, event := range events {
		switch event["type"] {
		case "content_block_start":
			index := int(event["index"].(float64))
			open[index] = true
			block := event["content_block"].(map[string]any)
			if block["type"] == "tool_use" {
				toolSeen = true
			}
		case "content_block_stop":
			open[int(event["index"].(float64))] = false
		case "content_block_delta":
			index := int(event["index"].(float64))
			assert.True(t, open[index], "delta on block %d that is not open: %+v", index, event)
		}
	}
	assert.True(t, toolSeen, "the tool_use block must be rendered")
}

// The reasoning held back while a tool call streamed its arguments is
// rendered once the turn ends, so it is not lost.
func TestStreamConverterHeldReasoningIsRendered(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Held thought."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)

	var thinking string
	for _, event := range events {
		if event["type"] != "content_block_delta" {
			continue
		}
		delta := event["delta"].(map[string]any)
		if delta["type"] == "thinking_delta" {
			thinking += delta["thinking"].(string)
		}
	}
	assert.Equal(t, "Held thought.", thinking, "the held reasoning must reach the client")
}

// TestStreamConverterEveryBlockIsClosed pins that every content block the
// converter opens is also closed.
//
// A block that is opened and never closed leaves the client with a dangling
// index: the Anthropic stream requires exactly one open block at a time, and
// a block that is never closed is never released. The reasoning held back
// while a tool call streamed its arguments opens a block of its own when it
// is flushed, so that block needs its own close before the next block opens
// and before the message ends.
func TestStreamConverterEveryBlockIsClosed(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Held thought."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","function":{"name":"get_weather","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Second thought."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)

	open := map[int]bool{}
	for _, event := range events {
		switch event["type"] {
		case "content_block_start":
			index := int(event["index"].(float64))
			assert.False(t, open[index], "block %d opened while still open", index)
			open[index] = true
		case "content_block_stop":
			index := int(event["index"].(float64))
			assert.True(t, open[index], "block %d stopped while not open", index)
			open[index] = false
		}
	}
	for index, isOpen := range open {
		assert.False(t, isOpen, "block %d is never closed", index)
	}
}

// Parallel tool calls can interleave their argument deltas. Anthropic streams
// one block at a time, so a later delta for the first call must not arrive
// after its block has been closed for the second call.
func TestStreamConverterInterleavedParallelToolCalls(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"ci"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Wait."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","function":{"name":"get_time","arguments":"{\"city\":\"Rome\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ty\":\"Paris\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Done."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)

	var order []string
	arguments := map[int]string{}
	thinking := ""
	open := map[int]bool{}
	for _, event := range events {
		switch event["type"] {
		case "content_block_start":
			index := int(event["index"].(float64))
			block := event["content_block"].(map[string]any)
			order = append(order, "start:"+block["type"].(string))
			open[index] = true
		case "content_block_delta":
			index := int(event["index"].(float64))
			assert.True(t, open[index], "delta on block %d that is not open: %+v", index, event)
			delta := event["delta"].(map[string]any)
			switch delta["type"] {
			case "input_json_delta":
				arguments[index] += delta["partial_json"].(string)
			case "thinking_delta":
				thinking += delta["thinking"].(string)
			}
		case "content_block_stop":
			index := int(event["index"].(float64))
			assert.True(t, open[index], "stop on block %d that is not open", index)
			open[index] = false
		}
	}
	for index, isOpen := range open {
		assert.False(t, isOpen, "block %d is never closed", index)
	}

	assert.Equal(t, []string{
		"start:tool_use", "start:thinking", "start:tool_use", "start:thinking",
	}, order, "block order = %v", order)
	assert.Equal(t, map[int]string{0: `{"city":"Paris"}`, 2: `{"city":"Rome"}`}, arguments)
	assert.Equal(t, "Wait.Done.", thinking)
}

// Reasoning queued between two fragments of a later (second) tool call must
// not split that call's block: gathering the call's fragments contiguously
// keeps every fragment on the open block, and the reasoning follows it.
func TestStreamConverterReasoningSplitsSecondToolArguments(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","function":{"name":"get_time","arguments":"{\"ci"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Between."},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"ty\":\"Rome\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)

	var order []string
	arguments := map[int]string{}
	thinking := ""
	open := map[int]bool{}
	for _, event := range events {
		switch event["type"] {
		case "content_block_start":
			index := int(event["index"].(float64))
			block := event["content_block"].(map[string]any)
			order = append(order, "start:"+block["type"].(string))
			open[index] = true
		case "content_block_delta":
			index := int(event["index"].(float64))
			assert.True(t, open[index], "delta on block %d that is not open: %+v", index, event)
			delta := event["delta"].(map[string]any)
			switch delta["type"] {
			case "input_json_delta":
				arguments[index] += delta["partial_json"].(string)
			case "thinking_delta":
				thinking += delta["thinking"].(string)
			}
		case "content_block_stop":
			index := int(event["index"].(float64))
			assert.True(t, open[index], "stop on block %d that is not open", index)
			open[index] = false
		}
	}
	for index, isOpen := range open {
		assert.False(t, isOpen, "block %d is never closed", index)
	}
	// The second call renders contiguously (both fragments together) before
	// the queued reasoning; no fragment lands on its stopped block.
	assert.Equal(t, []string{
		"start:tool_use", "start:tool_use", "start:thinking",
	}, order, "block order = %v", order)
	assert.Equal(t, map[int]string{0: `{"city":"Paris"}`, 1: `{"city":"Rome"}`}, arguments)
	assert.Equal(t, "Between.", thinking)
}

// Some providers repeat the current tool-call delta before sending more
// argument text. While that tool_use block is still open, an empty argument
// fragment is a no-op: it must not close the block or emit an empty delta.
func TestStreamConverterEmptyArgumentDeltaKeepsToolBlockOpen(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"ci"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":""}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ty\":\"Paris\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)
	toolBlocks, argumentDeltas := 0, 0
	arguments := ""
	open := map[int]bool{}
	toolIndex := -1
	for _, event := range events {
		switch event["type"] {
		case "content_block_start":
			index := int(event["index"].(float64))
			open[index] = true
			if block := event["content_block"].(map[string]any); block["type"] == "tool_use" {
				toolBlocks++
				toolIndex = index
			}
		case "content_block_stop":
			open[int(event["index"].(float64))] = false
		case "content_block_delta":
			index := int(event["index"].(float64))
			delta := event["delta"].(map[string]any)
			if delta["type"] == "input_json_delta" {
				argumentDeltas++
				assert.True(t, open[index], "input_json_delta on block %d that is not open proves the empty fragment closed it", index)
				assert.Equal(t, toolIndex, index, "every argument delta must target the still-open tool block")
				arguments += delta["partial_json"].(string)
			}
		}
	}
	assert.Equal(t, 1, toolBlocks, "the repeated delta must not open another tool_use block")
	assert.Equal(t, 2, argumentDeltas, "an empty argument fragment must not emit an input_json_delta")
	assert.Equal(t, `{"city":"Paris"}`, arguments)
}

// An empty fragment for a different call is a no-op while the current tool
// block streams: it must neither queue a second tool block nor emit anything.
func TestStreamConverterEmptyForeignArgumentDeltaIsIgnored(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"ci"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":""}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ty\":\"Paris\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	events := drainConverter(t, chatStream)

	toolBlocks, argumentDeltas := 0, 0
	arguments := ""
	for _, event := range events {
		switch event["type"] {
		case "content_block_start":
			if block := event["content_block"].(map[string]any); block["type"] == "tool_use" {
				toolBlocks++
			}
		case "content_block_delta":
			if delta := event["delta"].(map[string]any); delta["type"] == "input_json_delta" {
				argumentDeltas++
				arguments += delta["partial_json"].(string)
			}
		}
	}
	assert.Equal(t, 1, toolBlocks, "the empty foreign fragment must not queue a tool_use block")
	assert.Equal(t, 2, argumentDeltas, "the empty foreign fragment must not emit an input_json_delta")
	assert.Equal(t, `{"city":"Paris"}`, arguments)
}

// An upstream failure still reports the stream as failed, but content that
// was held while a tool call streamed must reach the client first.
func TestStreamConverterUpstreamErrorFlushesHeldContent(t *testing.T) {
	chatStream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"ci"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"Held thought."},"finish_reason":null}]}`,
		`data: {"error":{"message":"upstream failed","type":"server_error"}}`,
		"",
	}, "\n\n")

	events := drainConverterWithError(t, chatStream)

	var thinking string
	var failure map[string]any
	thinkingAt, errorAt := -1, -1
	for pos, event := range events {
		switch event["type"] {
		case "content_block_delta":
			delta := event["delta"].(map[string]any)
			if delta["type"] == "thinking_delta" {
				thinking += delta["thinking"].(string)
				thinkingAt = pos
			}
		case "error":
			failure = event["error"].(map[string]any)
			errorAt = pos
		}
	}
	assert.Equal(t, "Held thought.", thinking)
	require.NotNil(t, failure, "events = %+v", events)
	assert.Equal(t, "upstream failed", failure["message"])
	require.GreaterOrEqual(t, thinkingAt, 0, "held thinking must be emitted before the error event")
	assert.Less(t, thinkingAt, errorAt, "held content must precede the error event")
}

// Providers that name the member "reasoning" instead of "reasoning_content"
// (Groq, OpenRouter) must still produce thinking deltas.
func TestStreamConverterVendorReasoningMember(t *testing.T) {
	tests := []struct {
		name  string
		delta string
		want  string
	}{
		{name: "reasoning alone", delta: `{"reasoning":"Let me think."}`, want: "Let me think."},
		{name: "reasoning_content wins", delta: `{"reasoning_content":"Canonical.","reasoning":"Vendor."}`, want: "Canonical."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chatStream := strings.Join([]string{
				`data: {"id":"chatcmpl-1","model":"qwen/qwen3.6-27b","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
				`data: {"choices":[{"index":0,"delta":` + tt.delta + `,"finish_reason":null}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"391"},"finish_reason":null}]}`,
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
				"",
			}, "\n\n")

			events := drainConverter(t, chatStream)
			var thinking []string
			for _, event := range events {
				delta, ok := event["delta"].(map[string]any)
				if !ok || delta["type"] != "thinking_delta" {
					continue
				}
				thinking = append(thinking, delta["thinking"].(string))
			}
			assert.Equal(t, tt.want, strings.Join(thinking, ""))
		})
	}
}

// An error the upstream reports mid-stream reaches the client with its own
// message and the nearest Anthropic error type, instead of the generic
// incomplete-stream error.
func TestStreamConverterRelaysUpstreamError(t *testing.T) {
	start := `data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`
	tests := []struct {
		name     string
		tail     []string
		wantType string
		wantMsg  string
	}{
		{name: "server error then EOF", tail: []string{`data: {"error":{"message":"The server had an error processing your request.","type":"server_error"}}`},
			wantType: "api_error", wantMsg: "The server had an error processing your request."},
		{name: "rate limit then [DONE]", tail: []string{`data: {"error":{"message":"Rate limit reached","type":"rate_limit_exceeded"}}`, `data: [DONE]`},
			wantType: "rate_limit_error", wantMsg: "Rate limit reached"},
		{name: "anthropic rate limit in the code", tail: []string{`data: {"error":{"message":"Rate limit reached","type":"provider_error","code":"rate_limit_error"}}`},
			wantType: "rate_limit_error", wantMsg: "Rate limit reached"},
		{name: "responses bridge rate limit in the code", tail: []string{`data: {"error":{"message":"Rate limit reached","type":"server_error","code":"rate_limit_exceeded"}}`},
			wantType: "rate_limit_error", wantMsg: "Rate limit reached"},
		{name: "numeric code is ignored", tail: []string{`data: {"error":{"message":"Bad input","type":"invalid_request_error","code":400}}`},
			wantType: "invalid_request_error", wantMsg: "Bad input"},
		{name: "no upstream detail", tail: nil,
			wantType: "api_error", wantMsg: streaming.ErrStreamIncomplete.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := strings.Join(append([]string{start}, tt.tail...), "\n\n") + "\n\n"
			conv := NewStreamConverter(io.NopCloser(strings.NewReader(stream)), "fallback-model", 0)
			defer conv.Close() //nolint:errcheck

			out, err := io.ReadAll(conv)
			require.ErrorIs(t, err, streaming.ErrStreamIncomplete)

			var last map[string]any
			for line := range strings.SplitSeq(string(out), "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					require.NoError(t, json.Unmarshal([]byte(data), &last))
				}
			}
			assert.Equal(t, "error", last["type"])
			assert.Equal(t, map[string]any{"type": tt.wantType, "message": tt.wantMsg}, last["error"])
			assert.NotContains(t, string(out), "message_stop")
		})
	}
}

// An upstream error after the finish chunk still fails the turn: the stream
// broke, so it must not end with message_stop.
func TestStreamConverterUpstreamErrorAfterFinish(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"gpt","choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"error":{"message":"The server had an error processing your request.","type":"server_error"}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	conv := NewStreamConverter(io.NopCloser(strings.NewReader(stream)), "fallback-model", 0)
	defer conv.Close() //nolint:errcheck

	out, err := io.ReadAll(conv)
	require.ErrorIs(t, err, streaming.ErrStreamIncomplete)
	assert.NotContains(t, string(out), "message_stop")
	assert.Contains(t, string(out), "The server had an error processing your request.")
}

func TestStreamConverterIgnoresNonDataAndMalformedChunks(t *testing.T) {
	conv := NewStreamConverter(io.NopCloser(strings.NewReader("")), "fallback-model", 0)
	defer conv.Close() //nolint:errcheck
	converter := conv.(*streamConverter)

	require.False(t, converter.consumeLine([]byte("event: message_start")))
	require.False(t, converter.consumeLine([]byte(`data: not-json`)))
	assert.Equal(t, 0, converter.buffer.Len())
}

func TestStreamConverterCloseIsIdempotent(t *testing.T) {
	body := &closeTracker{Reader: strings.NewReader("")}
	conv := NewStreamConverter(body, "fallback-model", 0)

	require.NoError(t, conv.Close())
	require.NoError(t, conv.Close())
	assert.True(t, body.closed)
}

func TestStreamConverterFinishAndFinalizeAreOnceOnly(t *testing.T) {
	conv := NewStreamConverter(io.NopCloser(strings.NewReader("")), "fallback-model", 0)
	defer conv.Close() //nolint:errcheck
	converter := conv.(*streamConverter)

	converter.finalize()
	before := converter.buffer.Unread()
	converter.finish(nil)
	converter.finalize()
	assert.Equal(t, before, converter.buffer.Unread())
}

func TestStreamConverterSkipsBadReplayAndUnencodableEvents(t *testing.T) {
	converter := &streamConverter{buffer: streaming.NewStreamBuffer(1024)}
	defer converter.buffer.Release()

	converter.handleThinkingReplay(json.RawMessage(`{"anthropic":"invalid"}`))
	converter.handleThinkingReplay(json.RawMessage(`{"anthropic":{"thinking_blocks":[]}}`))
	converter.emit("bad", map[string]any{"value": make(chan int)})
	assert.Equal(t, 0, converter.buffer.Len())
}
