package anthropicapi

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/goccy/go-json"
)

// benchChatStream builds the chat SSE stream of one agent turn: reasoning,
// a few hundred text deltas, and one tool call whose arguments arrive in
// fragments. It returns the stream and the number of delta events the
// converter emits for it.
func benchChatStream() ([]byte, int) {
	const thinkingDeltas, textDeltas, argumentDeltas = 40, 300, 60
	var b strings.Builder
	chunk := func(delta string) {
		fmt.Fprintf(&b, "data: {\"id\":\"chatcmpl-bench\",\"object\":\"chat.completion.chunk\",\"created\":1765000000,\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":null}]}\n\n", delta)
	}
	chunk(`{"role":"assistant","content":""}`)
	for range thinkingDeltas {
		chunk(`{"reasoning_content":" weighing the options"}`)
	}
	for i := range textDeltas {
		// Quotes, a newline and HTML characters keep the escaping path honest.
		chunk(fmt.Sprintf(`{"content":" token%d \"x\" <b>\n"}`, i))
	}
	chunk(`{"tool_calls":[{"index":0,"id":"call_bench","type":"function","function":{"name":"read_file","arguments":""}}]}`)
	for range argumentDeltas {
		chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"\"path\":\"/src/"}}]}`)
	}
	b.WriteString("data: {\"id\":\"chatcmpl-bench\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
	b.WriteString("data: {\"id\":\"chatcmpl-bench\",\"model\":\"gpt-5\",\"choices\":[],\"usage\":{\"prompt_tokens\":1200,\"completion_tokens\":400,\"total_tokens\":1600}}\n\n")
	b.WriteString("data: [DONE]\n\n")
	return []byte(b.String()), thinkingDeltas + textDeltas + argumentDeltas
}

// BenchmarkStreamConverter converts one whole agent turn per op, read in
// 4 KiB pieces the way the response writer drains the converter.
func BenchmarkStreamConverter(b *testing.B) {
	stream, deltas := benchChatStream()
	read := make([]byte, 4096)
	b.SetBytes(int64(len(stream)))
	b.ReportAllocs()
	for b.Loop() {
		conv := NewStreamConverter(io.NopCloser(bytes.NewReader(stream)), "gpt-5", 1200)
		events := 0
		for {
			n, err := conv.Read(read)
			events += bytes.Count(read[:n], []byte("event: content_block_delta\n"))
			if err != nil {
				if err != io.EOF {
					b.Fatalf("read: %v", err)
				}
				break
			}
		}
		if err := conv.Close(); err != nil {
			b.Fatalf("close: %v", err)
		}
		if events != deltas {
			b.Fatalf("emitted %d delta events, want %d", events, deltas)
		}
	}
}

// BenchmarkStreamConverterDelta isolates one text delta: the chunk is decoded
// once up front, so an op is only the event encoding and its SSE framing.
func BenchmarkStreamConverterDelta(b *testing.B) {
	var chunk chatChunk
	payload := `{"id":"chatcmpl-bench","model":"gpt-5","choices":[{"index":0,"delta":{"content":" token \"x\" <b>\n"},"finish_reason":null}]}`
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		b.Fatalf("decode chunk: %v", err)
	}
	sc := NewStreamConverter(io.NopCloser(strings.NewReader("")), "gpt-5", 0).(*streamConverter)
	defer sc.Close() //nolint:errcheck
	sc.handleChunk(&chunk)
	sc.buffer.Consume(sc.buffer.Len())
	b.ReportAllocs()
	for b.Loop() {
		sc.handleChunk(&chunk)
		if sc.buffer.Len() == 0 {
			b.Fatal("no event emitted")
		}
		sc.buffer.Consume(sc.buffer.Len())
	}
}
