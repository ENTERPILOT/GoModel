package stringreplace

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/enterpilot/gomodel/internal/plugins/jsonargs"
	"github.com/enterpilot/gomodel/pluginapi"
)

// Code is the Decision.Code recorded when a rule matches and on_match is
// block, respond, or warn.
const Code = "string_replace_match"

// EditsContent reports whether this instance rewrites the text it matches.
// Every other on_match (block, respond, warn) leaves the request as it is.
func (p *Plugin) EditsContent() bool { return p.onMatch == OnMatchReplace }

// OnPrompt edits or inspects the text of the prompt messages of the
// configured roles, tool-result text included.
func (p *Plugin) OnPrompt(_ context.Context, x *pluginapi.Exchange) (pluginapi.Decision, error) {
	if x.Prompt == nil {
		return pluginapi.Allow(), nil
	}
	var targets []pluginapi.TextTarget
	for _, t := range x.Prompt.TextTargets() {
		if p.roles[t.Role] {
			targets = append(targets, t)
		}
	}
	if p.onMatch != OnMatchReplace {
		matches, units, _ := p.scan(targets, nil)
		return p.decide(matches, len(units)), nil
	}
	total, units, err := p.scan(targets, x.Prompt.SetTargetText)
	if err != nil {
		return pluginapi.Decision{}, err
	}
	return allowWith(replaceDetail(total, len(units))), nil
}

// OnResponse edits or inspects the text of every completion choice and the
// string values of its tool-call arguments: the client runs those, so a
// rule that holds for the text holds for them.
func (p *Plugin) OnResponse(_ context.Context, x *pluginapi.Exchange) (pluginapi.Decision, error) {
	if x.Response == nil {
		return pluginapi.Allow(), nil
	}
	targets := x.Response.TextTargets()
	calls := toolCalls(x.Response)
	if p.onMatch != OnMatchReplace {
		matches, units, _ := p.scan(targets, nil)
		n, touched, _ := p.scanArgs(calls, nil)
		for choice := range touched {
			units[unit{choice: choice}] = true
		}
		return p.decide(matches+n, len(units)), nil
	}
	total, units, err := p.scan(targets, x.Response.SetTargetText)
	if err != nil {
		return pluginapi.Decision{}, err
	}
	n, touched, err := p.scanArgs(calls, func(c toolCallRef, args json.RawMessage) error {
		return x.Response.SetToolArguments(c.choice, c.id, args)
	})
	if err != nil {
		return pluginapi.Decision{}, err
	}
	for choice := range touched {
		units[unit{choice: choice}] = true
	}
	return allowWith(replaceDetail(total+n, len(units))), nil
}

// toolCallRef is one tool call of a choice: where its arguments are.
type toolCallRef struct {
	choice int
	id     string
	args   json.RawMessage
}

// toolCalls lists the tool calls with arguments of every choice.
func toolCalls(c *pluginapi.Completion) []toolCallRef {
	var out []toolCallRef
	for i := range c.Choices {
		for _, part := range c.Choices[i].Message.Parts {
			if part.Kind == pluginapi.PartToolCall && part.ToolCall != nil && len(part.ToolCall.Arguments) > 0 {
				out = append(out, toolCallRef{choice: i, id: part.ToolCall.ID, args: part.ToolCall.Arguments})
			}
		}
	}
	return out
}

// argsRewrite applies the rules to the string values of the decoded
// arguments, each on its own, so keys, numbers and the JSON around the
// values stay as they are and a replacement is written back JSON-escaped.
// Arguments that are not a JSON object or array (or repeat a key) are
// counted as text — a JSON string decoded, so an escaped "<" is seen — and
// never rewritten, since the arguments must stay valid JSON. Returns the
// arguments to write back and the match count.
func (p *Plugin) argsRewrite(args json.RawMessage, rewrite bool) (json.RawMessage, int) {
	tree, values, ok := jsonargs.Strings(args)
	if !ok {
		return args, count(p.rules, jsonargs.Raw(args), whole)
	}
	n := 0
	for i, v := range values {
		if !rewrite {
			n += count(p.rules, v, whole)
			continue
		}
		out, k := apply(p.rules, v, whole)
		if k == 0 {
			continue
		}
		values[i] = out
		n += k
	}
	if n == 0 || !rewrite {
		return args, n
	}
	out, err := jsonargs.WithStrings(tree, values)
	if err != nil {
		return args, n
	}
	return out, n
}

// scanArgs applies the rules to each call's arguments. With a nil set the
// text is only counted; otherwise every rewritten call is written back
// through set. Returns the match count and the choices with a match.
func (p *Plugin) scanArgs(calls []toolCallRef, set func(toolCallRef, json.RawMessage) error) (int, map[int]bool, error) {
	total := 0
	touched := map[int]bool{}
	for _, c := range calls {
		out, n := p.argsRewrite(c.args, set != nil)
		if n == 0 {
			continue
		}
		total += n
		touched[c.choice] = true
		if set != nil && string(out) != string(c.args) {
			if err := set(c, out); err != nil {
				return total, touched, err
			}
		}
	}
	return total, touched, nil
}

// unit identifies the message or choice a target belongs to.
type unit struct {
	message string
	choice  int
}

// scan applies the rules to each target on its own and returns the number of
// matches and the messages (or choices) with at least one match.
// With a nil set the text is only counted; otherwise every rewritten target
// is written back through set. Block, respond and warn therefore agree with
// replace on what is a match: text split across two parts is matched in no
// mode.
func (p *Plugin) scan(targets []pluginapi.TextTarget, set func(pluginapi.TextTarget, string) error) (int, map[unit]bool, error) {
	total := 0
	units := map[unit]bool{}
	for _, t := range targets {
		if set == nil {
			n := count(p.rules, t.Text, whole)
			if n > 0 {
				total += n
				units[unit{t.MessageID, t.Choice}] = true
			}
			continue
		}
		out, n := apply(p.rules, t.Text, whole)
		if n == 0 {
			continue
		}
		if err := set(t, out); err != nil {
			return total, units, err
		}
		total += n
		units[unit{t.MessageID, t.Choice}] = true
	}
	return total, units, nil
}

// StreamPolicy transforms text deltas in flight for replace and warn, and
// buffers the whole stream for block and respond so the decision is taken
// on the assembled completion before anything reaches the client.
func (p *Plugin) StreamPolicy() pluginapi.StreamPolicy {
	switch p.onMatch {
	case OnMatchBlock, OnMatchRespond:
		return pluginapi.StreamPolicy{Mode: pluginapi.StreamBuffer}
	default:
		return pluginapi.StreamPolicy{Mode: pluginapi.StreamTransform, LookbehindChars: p.lookbehind}
	}
}

// OnStreamEvent rewrites text deltas for replace, remembers matches for
// warn, and passes everything else through. Each window is matched on its
// own, so a match split across two deltas is found at the end of the
// window. A tool call's argument window is matched as the provider sends
// it, inside its JSON string literals only: a replacement is written
// JSON-escaped, so the arguments stay valid JSON; numbers and the JSON
// structure are never touched. The decoded view of [Plugin.OnResponse]
// is what block and respond decide on (they buffer the stream).
func (p *Plugin) OnStreamEvent(_ context.Context, x *pluginapi.Exchange, ev *pluginapi.StreamEvent) (pluginapi.StreamDecision, error) {
	if ev == nil || (ev.Kind != pluginapi.EventTextDelta && ev.Kind != pluginapi.EventToolCallDelta) || ev.Text == "" {
		return pluginapi.Pass(), nil
	}
	w := span{skip: overlapBytes(ev), hold: p.lookbehind, final: ev.Final}
	var ok func(string, []int) bool
	var enc func(string) string
	if ev.Kind == pluginapi.EventToolCallDelta {
		ok, enc = inJSONString, jsonEscape
	}
	switch p.onMatch {
	case OnMatchReplace:
		out, n := applyWhere(p.rules, ev.Text, w, ok, enc)
		if n == 0 {
			return pluginapi.Pass(), nil
		}
		p.addCount(x, n)
		return pluginapi.Replace(out), nil
	case OnMatchWarn:
		if n := countWhere(p.rules, ev.Text, w, ok); n > 0 {
			p.addCount(x, n)
		}
	}
	return pluginapi.Pass(), nil
}

// inJSONString reports whether the match lies wholly inside a JSON string
// literal of s: between unescaped quotes on both ends, with no quote of
// its own. A literal that opens before the window starts is not seen as
// one.
func inJSONString(s string, m []int) bool {
	return m[1] > m[0] && insideString(s, m[0]) && insideString(s, m[1]-1) && !strings.Contains(s[m[0]:m[1]], `"`)
}

// insideString reports whether position pos of s lies between an opening
// and a closing quote, counting unescaped quotes before it.
func insideString(s string, pos int) bool {
	open := false
	for i := 0; i < pos; i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			open = !open
		}
	}
	return open
}

// jsonEscape writes a replacement the way a JSON string carries it.
func jsonEscape(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return s
	}
	return string(b[1 : len(b)-1])
}

// OnStreamEnd reports a warning when on_match is warn and a rule matched
// during the stream; otherwise it allows.
func (p *Plugin) OnStreamEnd(_ context.Context, x *pluginapi.Exchange) (pluginapi.Decision, error) {
	n := p.streamCount(x)
	switch {
	case p.onMatch == OnMatchWarn && n > 0:
		return p.enforcement.Enforce(Code, map[string]any{"matches": n}), nil
	case p.onMatch == OnMatchReplace && n > 0:
		return allowWith(map[string]any{"replacements": n}), nil
	}
	return pluginapi.Allow(), nil
}

func (p *Plugin) addCount(x *pluginapi.Exchange, n int) {
	if x == nil || x.Values == nil {
		return
	}
	x.Values.Set(p.key+":stream_matches", p.streamCount(x)+n)
}

func (p *Plugin) streamCount(x *pluginapi.Exchange) int {
	if x == nil {
		return 0
	}
	v, _ := x.Values.Get(p.key + ":stream_matches")
	n, _ := v.(int)
	return n
}

// decide turns a match count into the block, respond, or warn decision.
func (p *Plugin) decide(matches, messages int) pluginapi.Decision {
	if matches == 0 {
		return pluginapi.Allow()
	}
	return p.enforcement.Enforce(Code, map[string]any{"matches": matches, "messages": messages})
}

func replaceDetail(replacements, messages int) map[string]any {
	return map[string]any{"replacements": replacements, "messages": messages}
}

func allowWith(detail any) pluginapi.Decision {
	return pluginapi.Decision{Action: pluginapi.ActionAllow, Detail: detail}
}
