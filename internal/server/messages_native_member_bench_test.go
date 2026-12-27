package server

import (
	"strconv"
	"strings"
	"testing"
)

// nativeMessagesBenchBody returns a Messages body of about size bytes shaped
// like agent traffic: the model first, then a long messages array of text,
// tool_use and tool_result blocks whose strings carry escapes, braces and
// brackets.
func nativeMessagesBenchBody(model string, size int) []byte {
	var b strings.Builder
	b.Grow(size + 4096)
	b.WriteString(`{"model":` + strconv.Quote(model) + `,"max_tokens":32000,"stream":true,"messages":[`)
	text := strings.Repeat(`func main() {\n\tfmt.Println(\"hello [world]\")\n}\n`, 20)
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		id := strconv.Itoa(i)
		b.WriteString(`{"role":"user","content":[{"type":"text","text":"` + text + `","cache_control":{"type":"ephemeral"}}]},`)
		b.WriteString(`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_` + id + `","name":"Read","input":{"file_path":"/src/main.go","limit":2000}}]},`)
		b.WriteString(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_` + id + `","content":"` + text + `"}]}`)
	}
	b.WriteString(`],"system":[{"type":"text","text":"You are a coding agent."}],"metadata":{"user_id":"bench"}}`)
	return []byte(b.String())
}

// BenchmarkSetMessagesModel measures the model edit every natively forwarded
// /v1/messages request makes, on a 500 KB body.
func BenchmarkSetMessagesModel(b *testing.B) {
	body := nativeMessagesBenchBody("claude-test", 500<<10)
	for _, bc := range []struct {
		name  string
		model string
	}{
		{"match", "claude-test"},
		{"rewrite", "claude-resolved-20260101"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				out, err := setMessagesModel(body, bc.model)
				if err != nil || len(out) == 0 {
					b.Fatal(err)
				}
			}
		})
	}
}
