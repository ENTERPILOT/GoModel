package server

import (
	"bytes"
	// encoding/json rather than goccy (ADR-0015): the reference editor below
	// is the decoder walk the gateway used to splice by, kept as the oracle.
	stdjson "encoding/json"
	"errors"
	"math/rand"
	"slices"
	"testing"
	"unicode"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpliceTopLevelMember(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		value string
		add   bool
		want  string
		// same reports that the body comes back as the slice it went in as.
		same bool
	}{
		{name: "matching value returns the body itself", body: `{"model":"new","a":1}`, value: `"new"`, add: true, want: `{"model":"new","a":1}`, same: true},
		{name: "absent member is left alone", body: `{"a":1}`, value: `"new"`, want: `{"a":1}`, same: true},
		{name: "absent member is added first", body: `{"a":1}`, value: `"new"`, add: true, want: `{"model":"new","a":1}`},
		{name: "added member keeps the whitespace after the brace", body: " {\n  \"a\": 1\n}\n", value: `"new"`, add: true, want: " {\"model\":\"new\",\n  \"a\": 1\n}\n"},
		{name: "empty object gains the member", body: `{}`, value: `"new"`, add: true, want: `{"model":"new"}`},
		{name: "empty object with whitespace gains the member", body: "\t{ \n} ", value: `"new"`, add: true, want: "\t{\"model\":\"new\" \n} "},
		{name: "member after leading whitespace is rewritten in place", body: "\r\n\t {\"a\":[1],\"model\":\"old\"}", value: `"new"`, want: "\r\n\t {\"a\":[1],\"model\":\"new\"}"},
		{name: "trailing space the decoder trims is kept", body: "{\"model\":\"old\"}\f\v\u00a0\n", value: `"new"`, want: "{\"model\":\"new\"}\f\v\u00a0\n"},
		{name: "member is added before trailing non-JSON space", body: "{\"a\":1}\f", value: `"new"`, add: true, want: "{\"model\":\"new\",\"a\":1}\f"},
		{name: "empty object is left alone", body: `{}`, value: `"new"`, want: `{}`, same: true},
		{name: "last duplicate is the one rewritten", body: `{"model":"a","b":1,"model":"c"}`, value: `"new"`, want: `{"model":"a","b":1,"model":"new"}`},
		{name: "last duplicate that matches leaves the first alone", body: `{"model":"a","model":"new"}`, value: `"new"`, add: true, want: `{"model":"a","model":"new"}`, same: true},
		{name: "first duplicate that matches does not stop the rewrite", body: `{"model":"new","model":"a"}`, value: `"new"`, want: `{"model":"new","model":"new"}`},
		{name: "escaped key names the member", body: `{"mod\u0065l":"a","b":1}`, value: `"new"`, add: true, want: `{"mod\u0065l":"new","b":1}`},
		{name: "escaped key is the last duplicate", body: `{"model":"a","\u006dodel":"b"}`, value: `"new"`, want: `{"model":"a","\u006dodel":"new"}`},
		{name: "other letter case is another member", body: `{"Model":"a"}`, value: `"new"`, add: true, want: `{"model":"new","Model":"a"}`},
		{name: "longer and shorter names are other members", body: `{"models":"a","mode":"b"}`, value: `"new"`, want: `{"models":"a","mode":"b"}`, same: true},
		{name: "nested members are not top-level", body: `{"a":{"model":"x"},"b":[{"model":"y"}]}`, value: `"new"`, want: `{"a":{"model":"x"},"b":[{"model":"y"}]}`, same: true},
		{name: "nested members do not stand in for an absent one", body: `{"a":{"model":"x"}}`, value: `"new"`, add: true, want: `{"model":"new","a":{"model":"x"}}`},
		{name: "member after nested objects and arrays", body: `{"a":{"b":[{"c":{}},[]]},"model":"old","d":[[1],{"e":[]}]}`, value: `"new"`, want: `{"a":{"b":[{"c":{}},[]]},"model":"new","d":[[1],{"e":[]}]}`},
		{name: "strings holding braces brackets and quotes", body: `{"a":"}],\"model\":\"x\",{[","model":"old","b":"\\"}`, value: `"new"`, want: `{"a":"}],\"model\":\"x\",{[","model":"new","b":"\\"}`},
		{name: "string value that spells a member", body: `{"note":"\"model\":\"fake\"","c":["\"model\"",":","x"]}`, value: `"new"`, add: true, want: `{"model":"new","note":"\"model\":\"fake\"","c":["\"model\"",":","x"]}`},
		{name: "string ending in an escaped backslash", body: `{"a":"x\\","model":"old"}`, value: `"new"`, want: `{"a":"x\\","model":"new"}`},
		{name: "whitespace around every token is kept", body: "{ \"a\" :\t1 ,\r\n \"model\"\n:\n\"old\"\n, \"b\" : [ ] }", value: `"new"`, want: "{ \"a\" :\t1 ,\r\n \"model\"\n:\n\"new\"\n, \"b\" : [ ] }"},
		{name: "multibyte text before the member", body: `{"a":"zażółć 🚀","model":"old"}`, value: `"new"`, want: `{"a":"zażółć 🚀","model":"new"}`},
		{name: "null value is replaced", body: `{"model":null,"a":1}`, value: `"new"`, want: `{"model":"new","a":1}`},
		{name: "number value is replaced", body: `{"a":1,"model":-1.5e3}`, value: `"new"`, want: `{"a":1,"model":"new"}`},
		{name: "literal value is replaced", body: `{"model":false}`, value: `"new"`, want: `{"model":"new"}`},
		{name: "object value is replaced whole", body: `{"model":{"a":[1,{"b":"}"}]},"c":1}`, value: `{"type":"x"}`, want: `{"model":{"type":"x"},"c":1}`},
		{name: "array value is replaced whole", body: `{"model":[1,"]",[2]] ,"c":1}`, value: `7`, want: `{"model":7 ,"c":1}`},
		{name: "shorter value", body: `{"model":"a-long-alias","a":1}`, value: `1`, want: `{"model":1,"a":1}`},
		{name: "equal value spelled another way is rewritten", body: `{"model":"n\u0065w"}`, value: `"new"`, want: `{"model":"new"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(tt.body)
			got, err := spliceTopLevelMember(body, "model", []byte(tt.value), tt.add)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
			assert.Equal(t, tt.body, string(body), "the input must not be modified")
			if tt.same {
				assert.Same(t, unsafe.SliceData(body), unsafe.SliceData(got), "an unchanged body is the same slice")
			}
			assertEditMatchesReference(t, body, "model", []byte(tt.value), tt.add)
		})
	}
}

func TestSpliceTopLevelMemberRefusesOtherBodies(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"array", `[1,2]`},
		{"array of objects", `[{"model":"a"}]`},
		{"string", `"model"`},
		{"number", `1`},
		{"null", `null`},
		{"literal", `true`},
		{"empty", ``},
		{"whitespace", " \n"},
		{"unclosed object", `{`},
		{"unclosed after a member", `{"model":"a"`},
		{"unclosed string", `{"model":"a}`},
		{"member without a value", `{"model":}`},
		{"member without a colon", `{"model" "a"}`},
		{"missing comma", `{"a":1 "model":"a"}`},
		{"trailing comma", `{"model":"a",}`},
		{"unquoted key", `{model:"a"}`},
		{"single-quoted key", `{'model':"a"}`},
		{"misspelled literal", `{"a":tru,"model":"a"}`},
		{"mismatched brackets", `{"a":[1},"model":"a"}`},
		{"control character in a string", "{\"a\":\"\x01\",\"model\":\"a\"}"},
		{"bad escape", `{"a":"\q","model":"a"}`},
		{"second value", `{"model":"a"}{"model":"b"}`},
		{"trailing bytes", `{"model":"a"} x`},
	}
	for _, tt := range tests {
		for _, add := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				_, err := spliceTopLevelMember([]byte(tt.body), "model", []byte(`"new"`), add)
				require.Error(t, err)
				assertEditMatchesReference(t, []byte(tt.body), "model", []byte(`"new"`), add)
			})
		}
	}
}

// edit is handed the member's value exactly as the body spells it, and nil
// when the body has no such member.
func TestEditTopLevelMemberPassesTheCurrentValue(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		add   bool
		found string
		calls int
	}{
		{name: "value without its surrounding whitespace", body: `{"a":1, "thinking" :  {"type": "enabled" }  ,"b":2}`, found: `{"type": "enabled" }`, calls: 1},
		{name: "last duplicate", body: `{"thinking":1,"thinking":[2, 3]}`, found: `[2, 3]`, calls: 1},
		{name: "string keeps its quotes and escapes", body: `{"thinking":"a\"b\u0041"}`, found: `"a\"b\u0041"`, calls: 1},
		{name: "absent with add", body: `{"a":1}`, add: true, calls: 1},
		{name: "absent without add is not edited", body: `{"a":1}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			got, err := editTopLevelMember([]byte(tt.body), "thinking", tt.add, func(found []byte) ([]byte, error) {
				calls++
				if tt.found == "" {
					assert.Nil(t, found)
				} else {
					assert.Equal(t, tt.found, string(found))
				}
				return []byte(`0`), nil
			})
			require.NoError(t, err)
			assert.Equal(t, tt.calls, calls)
			assertEditMatchesReference(t, []byte(tt.body), "thinking", []byte(`0`), tt.add)
			if tt.calls == 0 {
				assert.Equal(t, tt.body, string(got))
			}
		})
	}

	t.Run("edit error is returned", func(t *testing.T) {
		failed := errors.New("no edit")
		_, err := editTopLevelMember([]byte(`{"thinking":1}`), "thinking", false, func([]byte) ([]byte, error) { return nil, failed })
		require.ErrorIs(t, err, failed)
	})
}

// editSeedBodies are the bodies the differential tests start from.
var editSeedBodies = []string{
	`{"model":"my-alias","max_tokens":1024,"messages":[{"role":"user","content":[{"type":"text","text":"h\u00e9 \"q\" \\ {x} [y]","cache_control":{"type":"ephemeral"}}]}],"metadata":{"user_id":"u","n":[1,2.5e3,-0,true,false,null]},"thinking":{"type":"enabled","budget_tokens":10},"system":"s","stream":true}`,
	"{ \"max_tokens\" : 5 ,\n\t\"mod\\u0065l\" : \"x\" , \"tools\":[{\"name\":\"t\",\"input_schema\":{\"type\":\"object\"}}], \"model\":null }\n",
	`{"model":"a","output_config":{"effort":"high"},"model":"b","thinking":{"type":"adaptive"},"output_config":{}}`,
	`{"assets":{"a":{"part":"p"}},"state":[{"model":"nested"}],"note":"\"model\":\"fake\",}"}`,
	`{"messages":[]}`,
	`{}`,
	` {"model" : "claude-test"} `,
	`[{"model":"a"}]`,
	`{"model":"a"}{"model":"b"}`,
	`{"a":1,}`,
}

var editKeys = []string{"model", "max_tokens", "thinking", "output_config", "assets"}

var editValues = []string{`"claude-test"`, `1`, `{"type":"disabled"}`, `null`, `"b"`}

// The editor must agree with the decoder walk it replaced on every seed, for
// every member the gateway edits.
func TestEditTopLevelMemberMatchesReference(t *testing.T) {
	for _, body := range editSeedBodies {
		for _, key := range editKeys {
			for _, value := range editValues {
				assertEditMatchesReference(t, []byte(body), key, []byte(value), false)
				assertEditMatchesReference(t, []byte(body), key, []byte(value), true)
			}
		}
	}
}

// The same comparison on seeds with a few bytes replaced, dropped, inserted
// or swapped, which yields valid bodies of other shapes and malformed ones.
func TestEditTopLevelMemberMatchesReferenceOnMutations(t *testing.T) {
	alphabet := []byte("{}[]\",:\\ \n\ttfn0123456789.-+eEulmodel\x00\x01\xff")
	rng := rand.New(rand.NewSource(1))
	valid := 0
	for range 40000 {
		body := []byte(editSeedBodies[rng.Intn(len(editSeedBodies))])
		for edits := 1 + rng.Intn(3); edits > 0 && len(body) > 0; edits-- {
			at := rng.Intn(len(body))
			switch rng.Intn(4) {
			case 0:
				body[at] = alphabet[rng.Intn(len(alphabet))]
			case 1:
				body = slices.Delete(body, at, at+1)
			case 2:
				body = slices.Insert(body, at, alphabet[rng.Intn(len(alphabet))])
			case 3:
				other := rng.Intn(len(body))
				body[at], body[other] = body[other], body[at]
			}
		}
		if stdjson.Valid(body) {
			valid++
		}
		key := editKeys[rng.Intn(len(editKeys))]
		value := []byte(editValues[rng.Intn(len(editValues))])
		assertEditMatchesReference(t, body, key, value, rng.Intn(2) == 0)
		require.False(t, t.Failed(), "stopping at the first body that differs")
	}
	assert.Greater(t, valid, 1000, "the mutations must leave valid bodies to compare on")
}

func FuzzEditTopLevelMemberMatchesReference(f *testing.F) {
	for i, body := range editSeedBodies {
		f.Add([]byte(body), uint8(i), i%2 == 0)
	}
	f.Fuzz(func(t *testing.T, body []byte, pick uint8, add bool) {
		// A body this small cannot nest past encoding/json's depth limit,
		// which the reference has and the editor does not.
		if len(body) > 8<<10 {
			t.Skip()
		}
		key := editKeys[int(pick)%len(editKeys)]
		value := []byte(editValues[(int(pick)/len(editKeys))%len(editValues)])
		assertEditMatchesReference(t, body, key, value, add)
	})
}

// assertEditMatchesReference requires spliceTopLevelMember to return what the
// reference returns for a valid body: the same bytes or the same refusal,
// and the body itself whenever the reference leaves it unchanged. A
// malformed body must be refused, where space after the object that the
// Messages decoder trims does not make it malformed. The reference stops
// reading at the last member, so it lets through bodies with anything after
// it; the editor is stricter there and nowhere more lenient.
func assertEditMatchesReference(t *testing.T, body []byte, key string, value []byte, add bool) {
	t.Helper()
	original := bytes.Clone(body)
	want, wantErr := referenceSpliceTopLevelMember(body, key, value, add)
	got, gotErr := spliceTopLevelMember(body, key, value, add)
	assert.Equal(t, original, body, "the editor must not modify its input")

	if !stdjson.Valid(bytes.TrimRightFunc(body, unicode.IsSpace)) {
		assert.Error(t, gotErr, "malformed body %q must be refused", body)
		return
	}
	if wantErr != nil {
		assert.Error(t, gotErr, "body %q key %q: the reference refuses it", body, key)
		return
	}
	require.NoError(t, gotErr, "body %q key %q", body, key)
	assert.Equal(t, string(want), string(got), "body %q key %q add %v", body, key, add)
	if len(body) > 0 {
		assert.Equal(t,
			unsafe.SliceData(want) == unsafe.SliceData(body),
			unsafe.SliceData(got) == unsafe.SliceData(body),
			"body %q key %q: returned as the same slice", body, key)
	}
}

// referenceSpliceTopLevelMember is the editor as it was before it stopped
// decoding every member: an encoding/json token walk that reads each
// top-level value into a json.RawMessage and splices at the decoder's
// InputOffset.
func referenceSpliceTopLevelMember(body []byte, key string, value []byte, add bool) ([]byte, error) {
	dec := stdjson.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(stdjson.Delim); !ok || delim != '{' {
		return nil, errors.New("request body is not a JSON object")
	}
	var found stdjson.RawMessage
	var foundEnd int64
	open, empty := dec.InputOffset(), !dec.More()
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := keyTok.(string)
		var raw stdjson.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		if name != key {
			continue
		}
		found = raw
		foundEnd = dec.InputOffset()
	}
	if found == nil && !add {
		return body, nil
	}
	if found == nil {
		member, err := stdjson.Marshal(key)
		if err != nil {
			return nil, err
		}
		member = append(append(member, ':'), value...)
		if !empty {
			member = append(member, ',')
		}
		return slices.Concat(body[:open], member, body[open:]), nil
	}
	if bytes.Equal(found, value) {
		return body, nil
	}
	start := foundEnd - int64(len(found))
	return slices.Concat(body[:start], value, body[foundEnd:]), nil
}
