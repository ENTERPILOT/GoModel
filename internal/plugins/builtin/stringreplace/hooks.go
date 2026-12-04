package stringreplace

import (
	"context"
	"encoding/json"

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

// scanArgs applies the rules to the string values of each call's arguments
// on their own — decoded, so a JSON-escaped "<" is seen and the JSON
// around the values stays as it is. Arguments that are not a JSON object or
// array are counted as raw text and never rewritten, since the arguments
// must stay valid JSON. With a nil set the text is only counted; otherwise
// every rewritten call is written back through set. Returns the match
// count and the choices with a match.
func (p *Plugin) scanArgs(calls []toolCallRef, set func(toolCallRef, json.RawMessage) error) (int, map[int]bool, error) {
	total := 0
	touched := map[int]bool{}
	for _, c := range calls {
		tree, values, ok := jsonargs.Strings(c.args)
		if !ok {
			// Not a JSON object or array: count what the raw text holds; a
			// rewrite could not be written back (the arguments must be JSON).
			if n := count(p.rules, string(c.args), whole); n > 0 {
				total += n
				touched[c.choice] = true
			}
			continue
		}
		changed := false
		for i, v := range values {
			if set == nil {
				if n := count(p.rules, v, whole); n > 0 {
					total += n
					touched[c.choice] = true
				}
				continue
			}
			out, n := apply(p.rules, v, whole)
			if n == 0 {
				continue
			}
			values[i] = out
			changed = true
			total += n
			touched[c.choice] = true
		}
		if changed {
			args, err := jsonargs.WithStrings(tree, values)
			if err != nil {
				return total, touched, err
			}
			if err := set(c, args); err != nil {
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

// OnStreamEvent rewrites text and tool-call argument deltas for replace,
// remembers matches for warn, and passes everything else through. Each tool
// call's arguments are a window of their own, like a choice's text, so a
// match split across two deltas is found at the end of the window.
func (p *Plugin) OnStreamEvent(_ context.Context, x *pluginapi.Exchange, ev *pluginapi.StreamEvent) (pluginapi.StreamDecision, error) {
	if ev == nil || (ev.Kind != pluginapi.EventTextDelta && ev.Kind != pluginapi.EventToolCallDelta) || ev.Text == "" {
		return pluginapi.Pass(), nil
	}
	w := span{skip: overlapBytes(ev), hold: p.lookbehind, final: ev.Final}
	switch p.onMatch {
	case OnMatchReplace:
		out, n := apply(p.rules, ev.Text, w)
		if n == 0 {
			return pluginapi.Pass(), nil
		}
		p.addCount(x, n)
		return pluginapi.Replace(out), nil
	case OnMatchWarn:
		if n := count(p.rules, ev.Text, w); n > 0 {
			p.addCount(x, n)
		}
	}
	return pluginapi.Pass(), nil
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
