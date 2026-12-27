package llmclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

type pointerMarshaler struct{ v string }

func (p *pointerMarshaler) MarshalJSON() ([]byte, error) {
	return []byte(`{ "v" : "` + p.v + `" }`), nil
}

// Everything but a non-nil chat or Responses request still goes through
// json.Marshal, and a request without top-level unknown members encodes to the
// same bytes either way: nested unknown members are still compacted and
// HTML-escaped by the encoder.
func TestMarshalBody_SameBytesAsJSONMarshal(t *testing.T) {
	chat, err := core.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","x_msg": { "a" : "<&>" },`+
		`"content":[{"type":"text","text":"<t>&`+"\u2028"+`","x_part": [ 1 ]},`+
		`{"type":"image_url","image_url":{"url":"http://x/?a=1&b=2","x_img": {"k" : "<"}}}]}],`+
		`"tools":[{"type":"function","function":{"name":"f","parameters":{"type" : "object","description":"a<b"}}}]}`), nil)
	require.NoError(t, err)
	responses, err := core.DecodeResponsesRequest([]byte(`{"model":"m","input":[{"role":"user","content":"<i>", "x_item" : [ 1 ]}]}`), nil)
	require.NoError(t, err)

	tests := []struct {
		name string
		body any
		want string
	}{
		{name: "chat request", body: chat},
		{name: "responses request", body: responses},
		{name: "chat request value", body: *chat},
		{name: "nil chat request", body: (*core.ChatRequest)(nil), want: "null"},
		{name: "nil responses request", body: (*core.ResponsesRequest)(nil), want: "null"},
		{name: "raw message", body: json.RawMessage(`{ "a" : "<" }`), want: `{"a":"\u003c"}`},
		{name: "pointer receiver marshaler", body: &pointerMarshaler{v: "x"}, want: `{"v":"x"}`},
		{name: "nil pointer receiver marshaler", body: (*pointerMarshaler)(nil), want: "null"},
		{name: "map", body: map[string]string{"model": "<m>"}, want: `{"model":"\u003cm\u003e"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want, err := json.Marshal(tt.body)
			require.NoError(t, err)
			if tt.want != "" {
				require.Equal(t, tt.want, string(want))
			}

			got, err := marshalBody(tt.body)
			require.NoError(t, err)
			assert.Equal(t, string(want), string(got))
		})
	}
}

// Top-level unknown members are the one place the bytes differ from
// json.Marshal: they keep the client's whitespace and its unescaped <, >, &,
// U+2028 and U+2029. The JSON value is the same.
func TestMarshalBody_TopLevelUnknownMembersAsWritten(t *testing.T) {
	const unknown = `"x_ws":{ "a" : [ 1 ,` + "\n" + ` 2 ] ,` + "\t" + `"b":"c" },"x_html":"<c>&` + "\u2028\u2029" + `","x_esc":"\u003c\/"`
	const compacted = `"x_ws":{"a":[1,2],"b":"c"},"x_html":"\u003cc\u003e\u0026\u2028\u2029","x_esc":"\u003c\/"`

	chat, err := core.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"<hi>"}], `+unknown+` }`), nil)
	require.NoError(t, err)
	responses, err := core.DecodeResponsesRequest([]byte(`{"model":"m","input":"<hi>", `+unknown+` }`), nil)
	require.NoError(t, err)

	tests := []struct {
		name  string
		body  any
		known string
	}{
		{name: "chat request", body: chat, known: `{"model":"m","messages":[{"role":"user","content":"\u003chi\u003e"}],`},
		{name: "responses request", body: responses, known: `{"model":"m","input":"\u003chi\u003e",`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			viaMarshal, err := json.Marshal(tt.body)
			require.NoError(t, err)
			require.Equal(t, tt.known+compacted+"}", string(viaMarshal))

			got, err := marshalBody(tt.body)
			require.NoError(t, err)
			assert.Equal(t, tt.known+unknown+"}", string(got))
			assert.JSONEq(t, string(viaMarshal), string(got))
		})
	}
}

// A request whose unknown members were built from invalid raw JSON is still
// rejected here instead of reaching the provider: marshalBody fails exactly
// where json.Marshal does.
func TestMarshalBody_RejectsWhatJSONMarshalRejects(t *testing.T) {
	fragments := []string{
		"1", `"ok"`, `{"a":[1,2]}`, `1,"model":"other"`,
		"tru", "nul", "True", "01", "1.", ".5", "+1", "-", "1e", "0x10", "NaN", "Infinity", "1 2",
		"\"a\tb\"", "\"a\nb\"", "\"a\x00b\"", "\"a\x1fb\"", "\"a\x7fb\"", `"\x"`, `"\u12"`, `"\ud800"`, "\"\xff\xfe\"", `"unterminated`,
		"[1,]", "[1,,2]", "[1 2]", "[tru]", `["\q"]`, "[", "{", `{"a":1,}`, `{"a"}`, `{a:1}`, `{"a":01}`, `{"a":1 "b":2}`, "{\"a\":\"\x01\"}",
		"'a'", "/*c*/1", `1},"model":{`, `1}`,
	}
	rejected := 0
	for _, fragment := range fragments {
		extra := core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"x": json.RawMessage(fragment)})
		bodies := map[string]any{
			"chat":      &core.ChatRequest{Model: "m", Messages: []core.Message{{Role: "user", Content: "hi"}}, ExtraFields: extra},
			"responses": &core.ResponsesRequest{Model: "m", Input: "hi", ExtraFields: extra},
		}
		for name, body := range bodies {
			want, wantErr := json.Marshal(body)
			got, err := marshalBody(body)
			if wantErr != nil {
				rejected++
				require.Error(t, err, "%s with unknown member %q", name, fragment)
				continue
			}
			require.NoError(t, err, "%s with unknown member %q", name, fragment)
			assert.JSONEq(t, string(want), string(got), "%s with unknown member %q", name, fragment)
		}
	}
	assert.Greater(t, rejected, 40, "json.Marshal accepted the malformed members, the test checks nothing")
}

// agentChatBody builds a coding-agent style chat request of at least size
// bytes: tool definitions, then turns whose tool results are full of escapes.
func agentChatBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"gpt-4o-mini","stream":true,"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}],"messages":[{"role":"system","content":"You are a coding agent."}`)
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, `,{"role":"user","content":%q}`, strings.Repeat("please fix the bug in the parser ", 4))
		fmt.Fprintf(&b, `,{"role":"assistant","content":"Let me read the file.","tool_calls":[{"id":"call_%06d","type":"function","function":{"name":"read","arguments":"{\"path\":\"/src/file_%d.go\"}"}}]}`, i, i)
		fmt.Fprintf(&b, `,{"role":"tool","tool_call_id":"call_%06d","content":%q}`, i, strings.Repeat("func main() {\n\tfmt.Println(\"hello\")\n}\n", min(150, 1+size/8192)))
	}
	b.WriteString(`],"prompt_cache_key":"session-1"}`)
	return []byte(b.String())
}

func BenchmarkMarshalBody(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{{"2KB", 2 << 10}, {"1MB", 1 << 20}} {
		req, err := core.DecodeChatRequest(agentChatBody(tc.size), nil)
		if err != nil {
			b.Fatal(err)
		}
		for _, encode := range []struct {
			name string
			fn   func(any) ([]byte, error)
		}{{"json.Marshal", json.Marshal}, {"marshalBody", marshalBody}} {
			b.Run(tc.name+"/"+encode.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := encode.fn(req); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
