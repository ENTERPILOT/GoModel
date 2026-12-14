package anthropicapi

import (
	"io"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// convertStream returns the raw Anthropic SSE the converter writes for chunks,
// each a chat.completion.chunk payload.
func convertStream(t *testing.T, chunks ...string) string {
	t.Helper()
	var chatStream strings.Builder
	for _, chunk := range chunks {
		chatStream.WriteString("data: " + chunk + "\n\n")
	}
	conv := NewStreamConverter(io.NopCloser(strings.NewReader(chatStream.String())), "fallback-model", 0)
	defer conv.Close() //nolint:errcheck

	out, err := io.ReadAll(conv)
	require.NoError(t, err)
	return string(out)
}

// The per-token events are written in the member order Anthropic's own API
// uses: type, index, delta, and type first inside the delta.
func TestStreamConverterBlockEventBytes(t *testing.T) {
	out := convertStream(t,
		`{"id":"chatcmpl-1","model":"gpt","choices":[{"delta":{"reasoning_content":"Hm."}}]}`,
		`{"choices":[{"delta":{"extra_content":{"anthropic":{"thinking_blocks":[{"type":"thinking","thinking":"Hm.","signature":"sig-1"}]}}}}]}`,
		`{"choices":[{"delta":{"content":"Hi"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"a\":"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	)

	for _, want := range []string{
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Hm."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-1"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`{"type":"content_block_stop","index":2}`,
	} {
		event := "content_block_delta"
		if strings.Contains(want, "content_block_stop") {
			event = "content_block_stop"
		}
		assert.Contains(t, out, "event: "+event+"\ndata: "+want+"\n\n")
	}
}

// A delta string is escaped exactly as the same string is inside a map, which
// is how these events were encoded before and how the once-per-stream events
// still are: HTML characters, invalid UTF-8 and control characters included.
func TestStreamConverterDeltaEscapingMatchesMapEncoding(t *testing.T) {
	values := []string{
		`<script>alert("x") && 1 > 0</script>`,
		"invalid \xff\xfe utf-8 \xed\xa0\x80",
		"separators   and  ",
		"control \x00\x01\x08\x0c\x1f\x7f",
		"tab\tnewline\ncarriage\rreturn",
		`quote " backslash \ slash /`,
		"emoji 😀 accents é 日本語",
	}
	deltas := []struct {
		member string
		delta  func(value string) blockDelta
	}{
		{"text", func(v string) blockDelta { return blockDelta{Type: "text_delta", Text: v} }},
		{"thinking", func(v string) blockDelta { return blockDelta{Type: "thinking_delta", Thinking: v} }},
		{"partial_json", func(v string) blockDelta { return blockDelta{Type: "input_json_delta", PartialJSON: v} }},
		{"signature", func(v string) blockDelta { return blockDelta{Type: "signature_delta", Signature: v} }},
	}

	sc := &streamConverter{}
	defer sc.buffer.Release()
	for _, d := range deltas {
		for _, value := range values {
			delta := d.delta(value)
			sc.emitDelta(3, delta)

			fromMap, err := json.Marshal(map[string]any{d.member: value})
			require.NoError(t, err)
			member := strings.TrimSuffix(strings.TrimPrefix(string(fromMap), "{"), "}")
			want := "event: content_block_delta\ndata: " +
				`{"type":"content_block_delta","index":3,"delta":{"type":"` + delta.Type + `",` + member + "}}\n\n"
			assert.Equal(t, want, string(sc.buffer.Unread()), "%s delta carrying %q", d.member, value)
			sc.buffer.Consume(sc.buffer.Len())
		}
	}
}

// blockDelta marks its value members omitempty, so no delta may be sent for
// an empty value: the event would lose the member its type requires.
func TestStreamConverterEmptyDeltasEmitNoEvent(t *testing.T) {
	out := convertStream(t,
		`{"id":"chatcmpl-1","model":"gpt","choices":[{"delta":{"role":"assistant","content":"","reasoning_content":"","reasoning":""}}]}`,
		`{"choices":[{"delta":{"extra_content":{"anthropic":{"thinking_blocks":[{"type":"thinking","thinking":"","signature":""}]}}}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	)

	assert.NotContains(t, out, "content_block_delta")
	assert.Contains(t, out, `"content_block":{"id":"call_1","input":{},"name":"f","type":"tool_use"}`)
}
