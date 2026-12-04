package stringreplace

import (
	"context"
	"encoding/json"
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

	for _, tt := range []struct{ name, cfg string }{
		{"block", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "block"}`},
		{"warn", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "warn"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlugin(t, tt.cfg)
			x := plugintest.Exchange(nil, toolCallCompletion(`{"q":"<PERSON_1>"}`))
			d, err := p.OnResponse(context.Background(), x)
			require.NoError(t, err)
			require.NotEqual(t, pluginapi.ActionAllow, d.Action, "a match inside tool-call arguments is a match")
			require.Equal(t, map[string]any{"matches": 1, "messages": 1}, d.Detail)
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

// Tool-call argument deltas are a window of their own: a placeholder split
// across two deltas is found when the window closes, in replace and in warn.
// Event 2 carries the tail event 1 held back in front of its new text, and
// Overlap is that tail's length — the host's lookbehind contract.
func TestStreamToolCallArgumentDeltas(t *testing.T) {
	events := []*pluginapi.StreamEvent{
		{Seq: 1, Kind: pluginapi.EventToolCallDelta, Call: 0, Tool: "lookup", Text: `{"q":"<PER`},
		{Seq: 2, Kind: pluginapi.EventToolCallDelta, Call: 0, Tool: "lookup", Text: `q":"<PERSON_1>"}`, Overlap: 8},
		{Seq: 3, Kind: pluginapi.EventToolCallDelta, Call: 1, Tool: "other", Text: `{"n":7}`, Final: true},
		{Seq: 4, Kind: pluginapi.EventFinish},
	}
	for _, tt := range []struct {
		name, cfg string
		texts     []string
		end       pluginapi.Action
		detail    map[string]any
	}{
		{"replace", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace", "stream_lookbehind": "8"}`,
			[]string{``, `q":"[Name]"}`, ``, ``}, pluginapi.ActionAllow, map[string]any{"replacements": 1}},
		{"warn", `{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "warn", "stream_lookbehind": "8"}`,
			[]string{``, ``, ``, ``}, pluginapi.ActionWarn, map[string]any{"matches": 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlugin(t, tt.cfg)
			x := plugintest.Exchange(nil, nil)
			var got []string
			for _, ev := range events {
				d, err := p.OnStreamEvent(context.Background(), x, ev)
				require.NoError(t, err)
				got = append(got, d.Text)
			}
			d, err := p.OnStreamEnd(context.Background(), x)
			require.NoError(t, err)
			assert.Equal(t, tt.texts, got)
			assert.Equal(t, tt.end, d.Action)
			assert.Equal(t, tt.detail, d.Detail)
		})
	}
}
