package presidio

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/enterpilot/gomodel/pluginapi"
	"github.com/enterpilot/gomodel/pluginapi/plugintest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A placeholder the restore cannot resolve reaches the client as it is —
// the model made it up, or a value was never mapped. unmapped decides what
// happens to it on the way out; the default keeps the old behaviour.
func TestUnmappedDecision(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	for _, tt := range []struct {
		name, cfg, reply, wantText string
		wantAction                 pluginapi.Action
		wantDetail                 map[string]any
	}{
		{"default leaves it", `{"restore": true}`, "Hi <PERSON_7>.", "Hi <PERSON_7>.", pluginapi.ActionAllow, nil},
		{"allow", `{"restore": true, "unmapped": "allow"}`, "Hi <PERSON_7>.", "Hi <PERSON_7>.", pluginapi.ActionAllow, nil},
		{"warn passes the text and records", `{"restore": true, "unmapped": "warn"}`, "Hi <PERSON_7>.", "Hi <PERSON_7>.", pluginapi.ActionWarn, map[string]any{"unmapped": 1, "messages": 1}},
		{"block rejects", `{"restore": true, "unmapped": "block"}`, "Hi <PERSON_7>.", "Hi <PERSON_7>.", pluginapi.ActionBlock, map[string]any{"unmapped": 1, "messages": 1}},
		{"replace swaps every one", `{"restore": true, "unmapped": "replace", "unmapped_text": "[Name]"}`, "Hi <PERSON_7> and <PERSON_8>.", "Hi [Name] and [Name].", pluginapi.ActionAllow, map[string]any{"unmapped": 2, "messages": 1}},
		{"replace may be empty", `{"restore": true, "unmapped": "replace", "unmapped_text": ""}`, "Hi <PERSON_7>.", "Hi .", pluginapi.ActionAllow, map[string]any{"unmapped": 1, "messages": 1}},
		{"markdown-escaped spelling counts too", `{"restore": true, "unmapped": "replace", "unmapped_text": "[Name]"}`, "Hi \\<PERSON\\_7\\>.", "Hi [Name].", pluginapi.ActionAllow, map[string]any{"unmapped": 1, "messages": 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlugin(t, a, tt.cfg)
			x := plugintest.Exchange(nil, plugintest.Completion(tt.reply))
			d, err := p.OnResponse(context.Background(), x)
			require.NoError(t, err)
			assert.Equal(t, tt.wantAction, d.Action)
			assert.Equal(t, tt.wantText, x.Response.Text(0))
			if tt.wantDetail == nil {
				assert.Empty(t, d.Detail)
			} else {
				assert.Equal(t, tt.wantDetail, d.Detail)
			}
		})
	}
}

// The decision covers tool-call arguments like the reply text, and a value
// that restores is not an unmapped placeholder.
func TestUnmappedToolCallArguments(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	x := plugintest.Exchange(plugintest.Prompt(plugintest.Text(pluginapi.RoleUser, "m1", "Call Ann.")), nil)
	prompt := newPlugin(t, a, `{"restore": true}`)
	_, err := prompt.OnPrompt(context.Background(), x)
	require.NoError(t, err)

	x.Response = plugintest.Completion("Hi <PERSON_1> and <PERSON_9>.")
	x.Response.Choices[0].Message.Parts = append(x.Response.Choices[0].Message.Parts, pluginapi.Part{
		Kind: pluginapi.PartToolCall, ToolCall: &pluginapi.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"q":"<PERSON_1> <PERSON_9>","n":1}`)},
	})
	p := newPlugin(t, a, `{"restore": true, "unmapped": "replace", "unmapped_text": "[Name]"}`)
	d, err := p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionAllow, d.Action)
	assert.Equal(t, "Hi Ann and [Name].", x.Response.Text(0), "the mapped value restores, the other one is replaced")
	assert.JSONEq(t, `{"q":"Ann [Name]","n":1}`, string(x.Response.Choices[0].Message.Parts[1].ToolCall.Arguments))
	assert.Equal(t, 2, d.Detail.(map[string]any)["unmapped"], "text and arguments together")

	p = newPlugin(t, a, `{"restore": true, "unmapped": "block"}`)
	x.Response = plugintest.Completion("")
	x.Response.Choices[0].Message.Parts = []pluginapi.Part{
		{Kind: pluginapi.PartToolCall, ToolCall: &pluginapi.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"q":"<PERSON_9>"}`)}},
	}
	d, err = p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionBlock, d.Action, "a placeholder the client would run is blocked like one in the text")
}

// An object key is neither analyzed nor rewritten; a placeholder in one
// is counted for unmapped all the same, and comes before a blocking
// entity — an action of respond must not turn it into a reply.
func TestUnmappedArgumentKeys(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	call := func(args string) *pluginapi.Exchange {
		x := plugintest.Exchange(nil, plugintest.Completion(""))
		x.Response.Choices[0].Message.Parts = []pluginapi.Part{
			{Kind: pluginapi.PartToolCall, ToolCall: &pluginapi.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(args)}},
		}
		return x
	}
	key := `{"<PERSON_9>": "x", "n": 1}` // a value with nothing to map, so only the key counts

	p := newPlugin(t, a, `{"restore": true, "unmapped": "block"}`)
	d, err := p.OnResponse(context.Background(), call(key))
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionBlock, d.Action, "a placeholder in a key is blocked like one in a value")
	assert.Equal(t, CodeUnmapped, d.Code)

	p = newPlugin(t, a, `{"restore": true, "unmapped": "replace", "unmapped_text": "[Name]"}`)
	x := call(key)
	d, err = p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionAllow, d.Action)
	assert.JSONEq(t, `{"<PERSON_9>": "x", "n": 1}`, string(x.Response.Choices[0].Message.Parts[0].ToolCall.Arguments), "the key stays")
	assert.Equal(t, 1, d.Detail.(map[string]any)["unmapped"], "counted")

	// Whatever unmapped says, the key stays: the reply is kept out of the
	// cache for it.
	p = newPlugin(t, a, `{"restore": true, "unmapped": "allow"}`)
	x = call(`{"<PERSON_9>": 1}`)
	d, err = p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionAllow, d.Action)
	assert.True(t, d.NoStore, "a key the client receives as it is")
	assert.NotContains(t, d.Detail, "unmapped", "allow counts nothing, as for a value")

	// Arguments that are not an object or array — a string the host
	// wrapped around bare text — are never rewritten, but counted.
	p = newPlugin(t, a, `{"restore": true, "unmapped": "block"}`)
	d, err = p.OnResponse(context.Background(), call(`"lookup <PERSON_9>"`))
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionBlock, d.Action, "bare-text arguments are counted as they are")

	// An object without string values is decodable: its key counts once.
	p = newPlugin(t, a, `{"restore": true, "unmapped": "replace", "unmapped_text": "[Name]"}`)
	x = call(`{"<PERSON_9>": 1}`)
	d, err = p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, 1, d.Detail.(map[string]any)["unmapped"], "the key, once")
	assert.True(t, d.NoStore)

	// A placeholder split across two text parts of one choice.
	p = newPlugin(t, a, `{"restore": true, "unmapped": "block"}`)
	x = plugintest.Exchange(nil, plugintest.Completion(""))
	x.Response.Choices[0].Message.Parts = []pluginapi.Part{
		{Kind: pluginapi.PartText, Text: "Hi <PERSON_"},
		{Kind: pluginapi.PartText, Text: "9>."},
	}
	d, err = p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionBlock, d.Action, "whole in the choice, in no part")

	p = newPlugin(t, a, `{"restore": true, "unmapped": "replace", "unmapped_text": "[Name]"}`)
	x = plugintest.Exchange(nil, plugintest.Completion(""))
	x.Response.Choices[0].Message.Parts = []pluginapi.Part{
		{Kind: pluginapi.PartText, Text: "Hi <PERSON_"},
		{Kind: pluginapi.PartText, Text: "9>."},
	}
	d, err = p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionAllow, d.Action)
	assert.Equal(t, "Hi <PERSON_9>.", x.Response.Text(0), "no part matches, so nothing is replaced")
	assert.True(t, d.NoStore, "but counted")
	assert.Equal(t, 1, d.Detail.(map[string]any)["unmapped"], "once")

	// With a blocking entity and action: respond, the unmapped block wins.
	p = newPlugin(t, a, `{"restore": true, "unmapped": "block", "block_entities": ["PERSON"], "action": "respond", "message": "No."}`)
	d, err = p.OnResponse(context.Background(), call(`{"q": "Ann <PERSON_9>"}`))
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionBlock, d.Action, "not a successful reply")
	assert.Equal(t, CodeUnmapped, d.Code)
}

// A tool listed to keep its placeholders keeps them without counting.
func TestUnmappedIgnoresKeptTools(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	p := newPlugin(t, a, `{"restore": true, "restore_tools_exclude": ["lookup"], "unmapped": "replace", "unmapped_text": "[Name]"}`)
	x := plugintest.Exchange(nil, plugintest.Completion(""))
	x.Response.Choices[0].Message.Parts = []pluginapi.Part{
		{Kind: pluginapi.PartToolCall, ToolCall: &pluginapi.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"q":"<PERSON_9>"}`)}},
	}
	d, err := p.OnResponse(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionAllow, d.Action)
	assert.Empty(t, d.Detail)
	assert.JSONEq(t, `{"q":"<PERSON_9>"}`, string(x.Response.Choices[0].Message.Parts[0].ToolCall.Arguments))
}

// Placeholder-shaped text in the prompt is not on its way out: the prompt
// phase never decides, whatever unmapped says.
func TestUnmappedOnlyInTheResponsePhase(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	p := newPlugin(t, a, `{"restore": true, "unmapped": "block"}`)
	x := plugintest.Exchange(plugintest.Prompt(
		plugintest.Text(pluginapi.RoleUser, "u1", "Hi."),
		plugintest.Text(pluginapi.RoleAssistant, "a1", "Hi <PERSON_7>.")), nil)
	d, err := p.OnPrompt(context.Background(), x)
	require.NoError(t, err)
	assert.Equal(t, pluginapi.ActionAllow, d.Action)
	assert.Equal(t, "Hi <PERSON_7>.", x.Prompt.Message("a1").Text())
}

// In a stream, block and warn are decided on the buffered completion; replace
// rewrites each delta it is in.
func TestUnmappedStream(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	for _, cfg := range []string{`{"restore": true, "unmapped": "block"}`, `{"restore": true, "unmapped": "warn"}`} {
		assert.Equal(t, pluginapi.StreamBuffer, newPlugin(t, a, cfg).StreamPolicy().Mode, cfg)
	}
	p := newPlugin(t, a, `{"restore": true, "unmapped": "replace", "unmapped_text": "[Name]"}`)
	assert.Equal(t, pluginapi.StreamTransform, p.StreamPolicy().Mode)
	x := plugintest.Exchange(nil, nil)
	d, err := p.OnStreamEvent(context.Background(), x, &pluginapi.StreamEvent{Kind: pluginapi.EventTextDelta, Text: "Hi <PERSON_7>."})
	require.NoError(t, err)
	assert.Equal(t, pluginapi.StreamReplace, d.Action)
	assert.Equal(t, "Hi [Name].", d.Text)

	// A streamed tool-call argument window is raw JSON: a key and a value
	// look the same, and two keys replaced alike would merge. Nothing is
	// replaced there — counted, and the reply kept out of the cache.
	sx := plugintest.Exchange(nil, nil)
	res, err := plugintest.RunStream(context.Background(), p, sx, []*pluginapi.StreamEvent{
		{Kind: pluginapi.EventToolCallDelta, Choice: 0, Call: 0, Tool: "lookup", Text: `{"<PERSON_7>":`},
		{Kind: pluginapi.EventToolCallDelta, Choice: 0, Call: 0, Tool: "lookup", Text: `1,"<PERSON_8>":2}`},
		{Kind: pluginapi.EventFinish, Choice: 0}})
	require.NoError(t, err)
	assert.Equal(t, `{"<PERSON_7>":1,"<PERSON_8>":2}`, res.ToolArguments[0][0], "streamed arguments stay as they are")
	assert.True(t, res.End.NoStore, "counted, and kept out of the cache")

	// A placeholder split across two text windows, which no window
	// matches: read with the tail of the window before, for the cache.
	split := newPlugin(t, a, `{"restore": true, "unmapped": "replace", "unmapped_text": "[Name]", "stream_chunk": 0, "stream_lookbehind": 0}`)
	ss := plugintest.Exchange(nil, nil)
	res, err = plugintest.RunStream(context.Background(), split, ss, []*pluginapi.StreamEvent{
		{Kind: pluginapi.EventTextDelta, Choice: 0, Text: "Hi <PERSON_"},
		{Kind: pluginapi.EventTextDelta, Choice: 0, Text: "7>."},
		{Kind: pluginapi.EventFinish, Choice: 0}})
	require.NoError(t, err)
	assert.True(t, res.End.NoStore, "a placeholder across windows")

	// A placeholder that begins after a rewritten entity in one window and
	// ends in the next: the rewritten window's end is the tail.
	sr := plugintest.Exchange(nil, nil)
	res, err = plugintest.RunStream(context.Background(), split, sr, []*pluginapi.StreamEvent{
		{Kind: pluginapi.EventTextDelta, Choice: 0, Text: "Hi <PERSON_7> <PERSON_"},
		{Kind: pluginapi.EventTextDelta, Choice: 0, Text: "8>."},
		{Kind: pluginapi.EventFinish, Choice: 0}})
	require.NoError(t, err)
	assert.Equal(t, "Hi [Name] <PERSON_8>.", res.Text[0], "the first is replaced, the split one passes as it is")
	assert.True(t, res.End.NoStore, "seen with the rewritten window's end")

	// A window rewritten for another entity: the placeholder that began
	// in the window before is still read with it.
	sq := plugintest.Exchange(nil, nil)
	res, err = plugintest.RunStream(context.Background(), split, sq, []*pluginapi.StreamEvent{
		{Kind: pluginapi.EventTextDelta, Choice: 0, Text: "Hi <PERSON_"},
		{Kind: pluginapi.EventTextDelta, Choice: 0, Text: "7>. Ann"},
		{Kind: pluginapi.EventFinish, Choice: 0}})
	require.NoError(t, err)
	assert.Equal(t, "Hi <PERSON_7>. [Name]", res.Text[0])
	assert.True(t, res.End.NoStore, "counted across the rewritten window")
}

func TestUnmappedConfigErrors(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	for _, tt := range []struct{ name, cfg, want string }{
		{"unknown value", `{"restore": true, "unmapped": "drop"}`, "unmapped"},
		{"type", `{"restore": true, "unmapped": 1}`, "unmapped must be"},
		{"replace needs a text", `{"restore": true, "unmapped": "replace"}`, "unmapped_text"},
		{"text without replace", `{"restore": true, "unmapped": "warn", "unmapped_text": "[Name]"}`, "unmapped_text"},
		{"needs restore", `{"unmapped": "block"}`, "unmapped needs restore"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := New().Init(context.Background(), json.RawMessage(tt.cfg), plugintest.NewHost())
			require.ErrorContains(t, err, tt.want)
		})
	}
	// allow with restore off is the default and must not fail.
	newPlugin(t, a, `{"unmapped": "allow"}`)
	// The dashboard submits every field, an empty unmapped_text included:
	// outside replace it is "not set", with replace it removes.
	newPlugin(t, a, `{"restore": true, "unmapped": "block", "unmapped_text": ""}`)
	newPlugin(t, a, `{"restore": true, "unmapped": "replace", "unmapped_text": ""}`)
}

// block and warn buffer the stream and decide on the assembled reply: a
// block rejects with the unmapped code whatever the action, so a respond
// stage does not turn it into a successful reply.
func TestUnmappedBufferedStream(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	events := []*pluginapi.StreamEvent{
		{Kind: pluginapi.EventTextDelta, Choice: 0, Text: "Hi <PERSON_"},
		{Kind: pluginapi.EventTextDelta, Choice: 0, Text: "7>."},
		{Kind: pluginapi.EventFinish, Choice: 0},
	}
	for _, tt := range []struct {
		cfg  string
		want pluginapi.Action
	}{
		{`{"restore": true, "unmapped": "block"}`, pluginapi.ActionBlock},
		{`{"restore": true, "unmapped": "block", "action": "respond"}`, pluginapi.ActionBlock},
		{`{"restore": true, "unmapped": "warn"}`, pluginapi.ActionWarn},
	} {
		t.Run(tt.cfg, func(t *testing.T) {
			p := newPlugin(t, a, tt.cfg)
			res, err := plugintest.RunStream(context.Background(), p, plugintest.Exchange(nil, nil), events)
			require.NoError(t, err)
			assert.Equal(t, tt.want, res.End.Action)
			assert.Equal(t, CodeUnmapped, res.End.Code)
			if tt.want == pluginapi.ActionBlock {
				assert.Nil(t, res.End.Response, "no synthetic reply")
				assert.Empty(t, res.Text, "nothing reaches the client")
			} else {
				assert.Equal(t, "Hi <PERSON_7>.", res.Text[0], "warn passes the text")
			}
		})
	}
}
