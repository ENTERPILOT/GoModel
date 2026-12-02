package geminiapi

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type trackingReadCloser struct {
	r      io.Reader
	closed int
}

func (t *trackingReadCloser) Read(p []byte) (int, error) {
	return t.r.Read(p)
}

func (t *trackingReadCloser) Close() error {
	t.closed++
	return nil
}

type errAfterReader struct {
	data []byte
	err  error
	sent bool
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, r.data)
		if n < len(r.data) {
			r.data = r.data[n:]
			r.sent = false
		}
		return n, nil
	}
	return 0, r.err
}

func (r *errAfterReader) Close() error { return nil }

func drainGeminiStream(t *testing.T, raw string) (string, []map[string]any) {
	t.Helper()
	conv := NewStreamConverter(io.NopCloser(strings.NewReader(raw)), "fallback-model")
	defer conv.Close() //nolint:errcheck

	outBytes, err := io.ReadAll(conv)
	require.NoError(t, err)
	return parseGeminiSSE(t, string(outBytes))
}

func parseGeminiSSE(t *testing.T, out string) (string, []map[string]any) {
	t.Helper()
	require.NotContains(t, out, "[DONE]", "Gemini SSE output must never contain [DONE]")
	var events []map[string]any
	for block := range strings.SplitSeq(out, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		for line := range strings.SplitSeq(block, "\n") {
			payload, ok := strings.CutPrefix(line, "data: ")
			require.True(t, ok, "unexpected non-data SSE line %q in output:\n%s", line, out)
			var decoded map[string]any
			require.NoError(t, json.Unmarshal([]byte(payload), &decoded), "invalid JSON in SSE event %q", payload)
			events = append(events, decoded)
		}
	}
	return out, events
}

func TestStreamConverterTextAndTrailingUsage(t *testing.T) {
	chatSSE := strings.Join([]string{
		": keepalive comment",
		`data: {"id":"chatcmpl-1","model":"deepseek-v4.1-flash-1017","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13,"prompt_tokens_details":{"cached_tokens":4}}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	_, events := drainGeminiStream(t, chatSSE)
	require.Len(t, events, 3)

	p0 := events[0]["candidates"].([]any)[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)
	p1 := events[1]["candidates"].([]any)[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)
	assert.Equal(t, "Hel", p0["text"])
	assert.Equal(t, "lo", p1["text"])

	final := events[2]
	cand := final["candidates"].([]any)[0].(map[string]any)
	assert.Equal(t, "STOP", cand["finishReason"])
	assert.Equal(t, "deepseek-v4.1-flash-1017", final["modelVersion"])
	assert.Equal(t, "chatcmpl-1", final["responseId"])
	usage := final["usageMetadata"].(map[string]any)
	assert.Equal(t, float64(11), usage["promptTokenCount"])
	assert.Equal(t, float64(2), usage["candidatesTokenCount"])
	assert.Equal(t, float64(13), usage["totalTokenCount"])
	assert.Equal(t, float64(4), usage["cachedContentTokenCount"])
}

func TestStreamConverterReasoningAndText(t *testing.T) {
	chatSSE := strings.Join([]string{
		`data: {"id":"c-r","model":"m","choices":[{"index":0,"delta":{"reasoning_content":"Think "}}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning":"more"}}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"Answer"}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":10,"total_tokens":15,"completion_tokens_details":{"reasoning_tokens":7}}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	_, events := drainGeminiStream(t, chatSSE)
	require.Len(t, events, 4)

	thought0 := events[0]["candidates"].([]any)[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)
	thought1 := events[1]["candidates"].([]any)[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)
	text2 := events[2]["candidates"].([]any)[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)
	assert.Equal(t, true, thought0["thought"])
	assert.Equal(t, "Think ", thought0["text"])
	assert.Equal(t, true, thought1["thought"])
	assert.Equal(t, "more", thought1["text"])
	_, hasThought := text2["thought"]
	assert.False(t, hasThought)
	assert.Equal(t, "Answer", text2["text"])

	final := events[3]
	assert.Equal(t, "MAX_TOKENS", final["candidates"].([]any)[0].(map[string]any)["finishReason"])
	assert.Equal(t, float64(7), final["usageMetadata"].(map[string]any)["thoughtsTokenCount"])
}

func TestStreamConverterFragmentedParallelToolCalls(t *testing.T) {
	chatSSE := strings.Join([]string{
		`data: {"id":"c-tc","model":"m","choices":[{"index":0,"delta":{"content":"Calling tools."}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"ping","arguments":""}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"weather","arguments":"{\"city\":"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Tokyo\"}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":12,"total_tokens":32}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	_, events := drainGeminiStream(t, chatSSE)
	require.Len(t, events, 2)

	final := events[1]
	cand := final["candidates"].([]any)[0].(map[string]any)
	assert.Equal(t, "STOP", cand["finishReason"])
	parts := cand["content"].(map[string]any)["parts"].([]any)
	require.Len(t, parts, 2)

	fc0 := parts[0].(map[string]any)["functionCall"].(map[string]any)
	fc1 := parts[1].(map[string]any)["functionCall"].(map[string]any)
	assert.Equal(t, "call_a", fc0["id"])
	assert.Equal(t, "weather", fc0["name"])
	assert.Equal(t, "Tokyo", fc0["args"].(map[string]any)["city"])
	assert.Equal(t, "call_b", fc1["id"])
	assert.Equal(t, "ping", fc1["name"])
	args1, hasArgs := fc1["args"].(map[string]any)
	assert.True(t, hasArgs)
	assert.Empty(t, args1)
}

func TestStreamConverterReusedWireIndex(t *testing.T) {
	chatSSE := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"a","arguments":"{\"k\":1}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c2","function":{"name":"b","arguments":"{\"k\":2}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	_, events := drainGeminiStream(t, chatSSE)
	require.Len(t, events, 1)
	parts := events[0]["candidates"].([]any)[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)
	require.Len(t, parts, 2)
	require.Equal(t, "c1", parts[0].(map[string]any)["functionCall"].(map[string]any)["id"])
	require.Equal(t, "c2", parts[1].(map[string]any)["functionCall"].(map[string]any)["id"])
}

func TestStreamConverterSplitReadBoundaries(t *testing.T) {
	chatSSE := "data:{\"id\":\"split\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"AB\"}}]}\r\n\r\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"CD\"},\"finish_reason\":\"stop\"}]}\r\n\r\n" +
		"data: [DONE]\r\n\r\n"

	conv := NewStreamConverter(io.NopCloser(iotest.OneByteReader(strings.NewReader(chatSSE))), "m")
	defer conv.Close() //nolint:errcheck

	var buf strings.Builder
	small := make([]byte, 3)
	for {
		n, err := conv.Read(small)
		if n > 0 {
			buf.Write(small[:n])
		}
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}

	_, events := parseGeminiSSE(t, buf.String())
	require.Len(t, events, 3)
}

func TestStreamConverterMidStreamError(t *testing.T) {
	chatSSE := strings.Join([]string{
		`data: {"id":"c-err","model":"m","choices":[{"index":0,"delta":{"content":"partial"}}]}`,
		`data: {"error":{"message":"Rate limit exceeded","type":"rate_limit_error","code":429}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	_, events := drainGeminiStream(t, chatSSE)
	require.Len(t, events, 2)
	errObj, ok := events[1]["error"].(map[string]any)
	require.True(t, ok, "expected error object in event[1], got %#v", events[1])
	require.Equal(t, float64(429), errObj["code"])
	require.Equal(t, "RESOURCE_EXHAUSTED", errObj["status"])
	require.Equal(t, "Rate limit exceeded", errObj["message"])
}

func TestStreamConverterTruncatedStream(t *testing.T) {
	wantErr := errors.New("upstream reset")
	conv := NewStreamConverter(&errAfterReader{
		data: []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n"),
		err:  wantErr,
	}, "m")
	defer conv.Close() //nolint:errcheck

	var out strings.Builder
	buf := make([]byte, 4096)
	var gotErr error
	for {
		n, err := conv.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if err != nil {
			gotErr = err
			break
		}
	}
	require.ErrorIs(t, gotErr, wantErr)
	_, events := parseGeminiSSE(t, out.String())
	require.Len(t, events, 2)
	require.Equal(t, "MAX_TOKENS", events[1]["candidates"].([]any)[0].(map[string]any)["finishReason"])
}

func TestStreamConverterClosePropagatesAndIdempotent(t *testing.T) {
	rc := &trackingReadCloser{
		r: strings.NewReader(`data: {"choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n"),
	}
	conv := NewStreamConverter(rc, "m")
	require.NoError(t, conv.Close())
	require.NoError(t, conv.Close())
	require.Equal(t, 1, rc.closed)
	buf := make([]byte, 16)
	n, err := conv.Read(buf)
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, io.EOF)
}
