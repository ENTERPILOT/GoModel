package stringreplace

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/enterpilot/gomodel/pluginapi"
	"github.com/enterpilot/gomodel/pluginapi/plugintest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toolCallCompletion is a completion whose only choice calls one tool.
func toolCallCompletion(args string) *pluginapi.Completion {
	c := plugintest.Completion("")
	c.Choices[0].Message.Parts = []pluginapi.Part{
		{Kind: pluginapi.PartText, Text: "Looking it up."},
		{Kind: pluginapi.PartToolCall, ToolCall: &pluginapi.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(args)}},
	}
	return c
}

// Tool-call arguments are text the client executes, so the rules apply to
// them as they do to the choice's text: every string value of the decoded
// JSON, in document order.
func TestResponseSeesToolCallArguments(t *testing.T) {
	for _, tt := range []struct{ name, cfg, wantArgs string }{
		{"replace", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace"}`, `{"q":"[Name]"}`},
		{"replace keeps other values", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace"}`, `{"q":"[Name]","n":7}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := `{"q":"<PERSON_1>"}`
			if tt.wantArgs == `{"q":"[Name]","n":7}` {
				args = `{"q":"<PERSON_1>","n":7}`
			}
			p := newPlugin(t, tt.cfg)
			x := plugintest.Exchange(nil, toolCallCompletion(args))
			d, err := p.OnResponse(context.Background(), x)
			require.NoError(t, err)
			require.Equal(t, pluginapi.ActionAllow, d.Action)
			got := string(x.Response.Choices[0].Message.Parts[1].ToolCall.Arguments)
			require.JSONEq(t, tt.wantArgs, got)
		})
	}

	for _, tt := range []struct {
		name, cfg string
		want      pluginapi.Action
	}{
		{"block", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "block"}`, pluginapi.ActionBlock},
		{"warn", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "warn"}`, pluginapi.ActionWarn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlugin(t, tt.cfg)
			x := plugintest.Exchange(nil, toolCallCompletion(`{"q":"<PERSON_1>"}`))
			d, err := p.OnResponse(context.Background(), x)
			require.NoError(t, err)
			assert.Equal(t, tt.want, d.Action, "the configured mode is honored inside tool-call arguments")
			assert.Equal(t, map[string]any{"matches": 1, "messages": 1}, d.Detail)
		})
	}

	t.Run("no match leaves the arguments untouched", func(t *testing.T) {
		p := newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "block"}`)
		x := plugintest.Exchange(nil, toolCallCompletion(`{"q":"ACME"}`))
		d, err := p.OnResponse(context.Background(), x)
		require.NoError(t, err)
		require.Equal(t, pluginapi.ActionAllow, d.Action)
	})

	t.Run("values only, keys and structure untouched", func(t *testing.T) {
		p := newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace"}`)
		x := plugintest.Exchange(nil, toolCallCompletion(`{"<PERSON_1>":"x <PERSON_2>","list":["<PERSON_3>",7,{"n":"<PERSON_4>"}],"keep":"ACME"}`))
		d, err := p.OnResponse(context.Background(), x)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"replacements": 3, "messages": 1}, d.Detail)
		require.JSONEq(t, `{"<PERSON_1>":"x [Name]","list":["[Name]",7,{"n":"[Name]"}],"keep":"ACME"}`, string(x.Response.Choices[0].Message.Parts[1].ToolCall.Arguments))
	})

	t.Run("a JSON-escaped placeholder is seen", func(t *testing.T) {
		p := newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace"}`)
		x := plugintest.Exchange(nil, toolCallCompletion(`{"q":"\u003cPERSON_1\u003e"}`))
		d, err := p.OnResponse(context.Background(), x)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"replacements": 1, "messages": 1}, d.Detail)
		require.JSONEq(t, `{"q":"[Name]"}`, string(x.Response.Choices[0].Message.Parts[1].ToolCall.Arguments))
	})

	t.Run("arguments that are not a JSON object are counted, never rewritten", func(t *testing.T) {
		p := newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "block"}`)
		x := plugintest.Exchange(nil, toolCallCompletion(`"grep <PERSON_1>"`))
		d, err := p.OnResponse(context.Background(), x)
		require.NoError(t, err)
		require.NotEqual(t, pluginapi.ActionAllow, d.Action)
		p = newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace"}`)
		x = plugintest.Exchange(nil, toolCallCompletion(`"grep <PERSON_1>"`))
		d, err = p.OnResponse(context.Background(), x)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"replacements": 1, "messages": 1}, d.Detail)
		require.Equal(t, `"grep <PERSON_1>"`, string(x.Response.Choices[0].Message.Parts[1].ToolCall.Arguments), "the arguments must stay valid JSON")
	})

	t.Run("a match in text and in a call counts the choice once", func(t *testing.T) {
		p := newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "block"}`)
		c := toolCallCompletion(`{"q":"<PERSON_1>"}`)
		c.Choices[0].Message.Parts[0].Text = "See <PERSON_2>."
		x := plugintest.Exchange(nil, c)
		d, err := p.OnResponse(context.Background(), x)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"matches": 2, "messages": 1}, d.Detail)
	})
}

// A tool call's argument window in a stream is matched as the provider
// sends it, inside JSON string literals only: a placeholder split across
// deltas is replaced when its window closes, a replacement comes out
// JSON-escaped, and a number is never touched. Driven through the host's
// stream driver, so the delivered arguments are what a client would run.
func TestStreamToolCallArgumentDeltas(t *testing.T) {
	events := func(chunks ...string) []*pluginapi.StreamEvent {
		var out []*pluginapi.StreamEvent
		for _, c := range chunks {
			out = append(out, &pluginapi.StreamEvent{Kind: pluginapi.EventToolCallDelta, Choice: 0, Call: 0, Tool: "lookup", Text: c})
		}
		return append(out, &pluginapi.StreamEvent{Kind: pluginapi.EventFinish, Choice: 0})
	}
	for _, tt := range []struct {
		name, cfg string
		chunks    []string
		wantArgs  string
		end       pluginapi.Action
		detail    map[string]any
	}{
		{"split across three deltas", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace"}`,
			[]string{`{"q":"<PER`, `SON_1>`, `","n":7}`}, `{"q":"[Name]","n":7}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a replacement is written JSON-escaped", `{"mode": "regex", "rules": "ACME => \"x\"\\n", "on_match": "replace"}`,
			[]string{`{"q":"ACME"}`}, `{"q":"\"x\"\n"}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a long value is matched after its opening quote left the window", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace", "stream_lookbehind": 8}`,
			[]string{`{"q":"` + strings.Repeat("x", 12), strings.Repeat("x", 12) + `<PER`, `SON_1>","n":7}`},
			`{"q":"` + strings.Repeat("x", 24) + `[Name]","n":7}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a match inside an escape is left alone", `{"mode": "regex", "rules": "n => X", "on_match": "replace"}`,
			[]string{`{"q":"\`, `n"}`}, `{"q":"\n"}`, pluginapi.ActionAllow, nil},
		{"a match inside a unicode escape is left alone", `{"mode": "regex", "rules": "e9 => X", "on_match": "replace"}`,
			[]string{`{"q":"\u00`, `e9"}`}, `{"q":"\u00e9"}`, pluginapi.ActionAllow, nil},
		{"a capture copies encoded text as it is", `{"mode": "regex", "rules": "(ACME[^\"]*) => $1!", "on_match": "replace"}`,
			[]string{`{"q":"ACME\n`, `next"}`}, `{"q":"ACME\nnext!"}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"the context grows with stream_lookbehind", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace", "stream_lookbehind": 70000}`,
			[]string{`{"q":"` + strings.Repeat("x", 66000), strings.Repeat("x", 500) + `<PERSON_1>"}`},
			`{"q":"` + strings.Repeat("x", 66500) + `[Name]"}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a later rule matches what an earlier one wrote", `{"mode": "regex", "rules": "ACME => XXXXXXXXXXXXXX\nXXXXXXXXXXXXXX => Y", "on_match": "replace"}`,
			[]string{`{"q":"ACME"}`}, `{"q":"Y"}`, pluginapi.ActionAllow, map[string]any{"replacements": 2}},
		{"the first hex digit of a unicode escape is not a start", `{"mode": "regex", "rules": "0041 => X", "on_match": "replace"}`,
			[]string{`{"q":"\u0041"}`}, `{"q":"\u0041"}`, pluginapi.ActionAllow, nil},
		{"a capture that ends in half an escape is left alone", `{"mode": "regex", "rules": "(ACME.)([^\"]*) => ${1}!", "on_match": "replace"}`,
			[]string{`{"q":"ACME\nnext"}`}, `{"q":"ACME\nnext"}`, pluginapi.ActionAllow, nil},
		{"a capture nothing copies need not lie on a boundary", `{"mode": "regex", "rules": "(ACME.)([^\"]*) => MASK", "on_match": "replace"}`,
			[]string{`{"q":"ACME\nnext"}`}, `{"q":"MASK"}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a named capture that splits an escape is still left alone", `{"mode": "regex", "rules": "(?P<x>ACME.)([^\"]*) => ${x}!", "on_match": "replace"}`,
			[]string{`{"q":"ACME\nnext"}`}, `{"q":"ACME\nnext"}`, pluginapi.ActionAllow, nil},
		{"the context holds a multibyte overlap in full", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace", "stream_lookbehind": 17000}`,
			[]string{`{"q":"` + strings.Repeat("😀", 17000), strings.Repeat("😀", 10) + `<PERSON_1>"}`},
			`{"q":"` + strings.Repeat("😀", 17010) + `[Name]"}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a $ inside a malformed brace is still a reference", `{"mode": "regex", "rules": "(ACME.)([^\"]*) => ${a$1}", "on_match": "replace"}`,
			[]string{`{"q":"ACME\nnext"}`}, `{"q":"ACME\nnext"}`, pluginapi.ActionAllow, nil},
		{"a duplicate name copies its first participating group only", `{"mode": "regex", "rules": "(?P<x>ACME)(?P<x>.)([^\"]*) => ${x}", "on_match": "replace"}`,
			[]string{`{"q":"ACME\nnext"}`}, `{"q":"ACME"}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a capture on character boundaries is copied as it is", `{"mode": "regex", "rules": "(ACME)([^\"]*) => ${1}!${2}", "on_match": "replace"}`,
			[]string{`{"q":"ACME\nnext"}`}, `{"q":"ACME!\nnext"}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a number is not a literal", `{"mode": "regex", "rules": "7 => X", "on_match": "replace"}`,
			[]string{`{"n":7,"q":"7"}`}, `{"n":7,"q":"X"}`, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"a rule that would break the JSON finds no literal to match", `{"mode": "regex", "rules": "n\": => \"k\":", "on_match": "replace"}`,
			[]string{`{"n":7}`}, `{"n":7}`, pluginapi.ActionAllow, nil},
		{"warn counts the window", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "warn"}`,
			[]string{`{"q":"<PER`, `SON_1>"}`}, `{"q":"<PERSON_1>"}`, pluginapi.ActionWarn, map[string]any{"matches": 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlugin(t, tt.cfg)
			res, err := plugintest.RunStream(context.Background(), p, plugintest.Exchange(nil, nil), events(tt.chunks...))
			require.NoError(t, err)
			assert.Equal(t, tt.wantArgs, res.ToolArguments[0][0], "delivered arguments: %+v", res.ToolArguments)
			assert.Equal(t, tt.end, res.End.Action)
			if tt.detail == nil {
				assert.Nil(t, res.End.Detail)
			} else {
				assert.Equal(t, tt.detail, res.End.Detail)
			}
		})
	}
}

// Arguments a host keeps as a JSON string (not a JSON object) are counted
// decoded, so an escaped "<" does not hide a placeholder from block.
func TestStringArgumentsAreCountedDecoded(t *testing.T) {
	p := newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "block"}`)
	x := plugintest.Exchange(nil, toolCallCompletion(`"grep \u003cPERSON_1\u003e"`))
	d, err := p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionBlock, d.Action)
	x = plugintest.Exchange(nil, toolCallCompletion(`"grep \u003cACME\u003e"`))
	d, err = p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionAllow, d.Action, "a clean string argument passes")
}

// An object that repeats a key would hide its earlier value from the
// rules: it is counted as text and never rewritten.
func TestRepeatedKeyIsMatchedAsText(t *testing.T) {
	p := newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "block"}`)
	x := plugintest.Exchange(nil, toolCallCompletion(`{"q":"<PERSON_1>","q":"safe"}`))
	d, err := p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionBlock, d.Action)
	p = newPlugin(t, `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace"}`)
	x = plugintest.Exchange(nil, toolCallCompletion(`{"q":"<PERSON_1>","q":"safe"}`))
	d, err = p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, `{"q":"<PERSON_1>","q":"safe"}`, string(x.Response.Choices[0].Message.Parts[1].ToolCall.Arguments), "never rewritten")
	assert.Equal(t, map[string]any{"replacements": 1, "messages": 1}, d.Detail)
}

// A window's start can be the second half of an escape; the intro before
// it belongs to the backslash run, so parity is counted across the cut.
func TestCharStartAfterAnEscapedWindowStart(t *testing.T) {
	for _, tt := range []struct {
		name         string
		s            string
		startEscaped bool
		want         bool
	}{
		{"two pairs, then a lone backslash before the match: not a start", `\\\\X`, true, false},
		{"a pair before the window and one in it: the match is a start", `\\\X`, true, true},
		{"an escaped letter before the match: a start", `nX`, true, true},
		{"no escape before the window: a lone backslash is an intro", `\X`, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i := len(tt.s) - 1
			assert.Equal(t, tt.want, charStart(tt.s, i, tt.startEscaped), "charStart(%q, %d, %v)", tt.s, i, tt.startEscaped)
		})
	}
}
