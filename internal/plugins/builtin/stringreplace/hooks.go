package stringreplace

import (
	"context"
	"encoding/json"
	"strconv"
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
// JSON-escaped, and numbers and the JSON structure are never touched. The
// literal context comes from what the call delivered so far (see
// argStream), so a value longer than the window is matched throughout. A
// match never splits a JSON escape. The decoded view of [Plugin.OnResponse]
// is what block and respond decide on (they buffer the stream).
func (p *Plugin) OnStreamEvent(_ context.Context, x *pluginapi.Exchange, ev *pluginapi.StreamEvent) (pluginapi.StreamDecision, error) {
	if ev == nil || (ev.Kind != pluginapi.EventTextDelta && ev.Kind != pluginapi.EventToolCallDelta) || ev.Text == "" {
		return pluginapi.Pass(), nil
	}
	w := span{skip: overlapBytes(ev), hold: p.lookbehind, final: ev.Final}
	var ok func(*rule, string, []int) bool
	var enc func(string) string
	var commit = func(string) {}
	if ev.Kind == pluginapi.EventToolCallDelta {
		win := p.argsWindow(x, ev)
		ok = func(r *rule, cur string, m []int) bool { return win.literal(cur, m, r) }
		enc = jsonEscape
		commit = win.commit
	}
	out := ev.Text
	switch p.onMatch {
	case OnMatchReplace:
		var n int
		out, n = applyWhere(p.rules, ev.Text, w, ok, enc)
		if n > 0 {
			p.addCount(x, n)
		}
	case OnMatchWarn:
		if n := countWhere(p.rules, ev.Text, w, ok); n > 0 {
			p.addCount(x, n)
		}
	}
	commit(out)
	if out == ev.Text {
		return pluginapi.Pass(), nil
	}
	return pluginapi.Replace(out), nil
}

// argsWindowCap bounds what a call keeps of its delivered arguments: the
// context a match needs, not the arguments. It grows with
// stream_lookbehind, which the host may hold back in full.
const argsWindowCap = 64 << 10

func (p *Plugin) argsCap() int {
	// stream_lookbehind counts characters; the overlap the host shows
	// is their bytes, up to four each.
	if c := 4*p.lookbehind + 1024; c > argsWindowCap {
		return c
	}
	return argsWindowCap
}

// argStream keeps the streamed tool calls of one request apart, in the
// Exchange's Values; it ends with the request.
type argStream struct {
	calls map[string]*argCall
}

// argCall is what one streamed tool call delivered so far, and how that
// text starts: inside a JSON string literal, or as the second half of an
// escape. A window holds only the last stream_lookbehind characters, so
// a long value's opening quote is gone when a later match comes; the
// literal context has to be carried from the earlier windows.
type argCall struct {
	recent  string
	open    bool
	escaped bool
}

// argsWindow is one tool-call window with the context of its call.
type argsWindow struct {
	full    string // what the call delivered so far, ending with the window
	base    int    // where the window starts in full
	open    bool   // full[0] lies inside a string literal
	escaped bool   // full[0] is the second half of an escape
	commit  func(string)
}

func (p *Plugin) argsWindow(x *pluginapi.Exchange, ev *pluginapi.StreamEvent) argsWindow {
	var c *argCall
	if x != nil && x.Values != nil {
		key := p.key + ":args"
		v, _ := x.Values.Get(key)
		st, _ := v.(*argStream)
		if st == nil {
			st = &argStream{calls: map[string]*argCall{}}
			x.Values.Set(key, st)
		}
		ck := strconv.Itoa(ev.Choice) + "/" + strconv.Itoa(ev.Call)
		c = st.calls[ck]
		if c == nil {
			c = &argCall{}
			st.calls[ck] = c
		}
	}
	overlap := overlapBytes(ev)
	cap := p.argsCap()
	if c == nil || overlap > len(c.recent) {
		// Alone: the first window, a host without a Values bag, or a
		// host that kept more than this call delivered. The window is
		// read from its own start.
		if c != nil {
			*c = argCall{}
		}
		return argsWindow{full: ev.Text, commit: func(out string) {
			if c != nil {
				c.delivered(out, cap)
			}
		}}
	}
	base := len(c.recent) - overlap
	full := c.recent[:base] + ev.Text
	return argsWindow{full: full, base: base, open: c.open, escaped: c.escaped, commit: func(out string) {
		c.delivered(full[:base]+out, cap)
	}}
}

// literal reports whether the match m of cur — the window as an earlier
// rule already rewrote it — lies wholly inside one JSON string literal of
// the call, on the boundaries of the literal's characters: between
// unescaped quotes on both ends, without a quote of its own, and without
// splitting an escape. The capture groups the replacement copies must lie
// on those boundaries too: a group is copied as it is by the expansion, so
// one ending in the backslash of an escape would carry half an escape into
// the output; a group nothing copies cannot.
func (w argsWindow) literal(cur string, m []int, r *rule) bool {
	full := w.full[:w.base] + cur
	boundary := func(pos int) bool { return charStart(full, pos, w.escaped) }
	if !insideMatch(full, w.base+m[0], w.base+m[1], w.open, w.escaped, boundary, len(full)) {
		return false
	}
	for k := 2; k+1 < len(m); k += 2 {
		if m[k] < 0 || !r.copies(k/2, m, r.re.SubexpNames()) {
			continue // a group that did not take part, or that nothing copies
		}
		a, b := w.base+m[k], w.base+m[k+1]
		if a == b {
			continue
		}
		if !boundary(a) || !boundary(b) {
			return false
		}
	}
	return true
}

// insideMatch is the literal test for one span [a,b) of full, which
// starts open (inside a literal) or not; a span that ends where the
// delivered text ends may be cut by the next delta, and a window holds
// such a match back until it is not at the end any more.
func insideMatch(full string, a, b int, open, escaped bool, boundary func(int) bool, end int) bool {
	if b <= a || strings.Contains(full[a:b], `"`) {
		return false
	}
	if !insideFrom(full, open, escaped, a) || !insideFrom(full, open, escaped, b-1) {
		return false
	}
	return boundary(a) && b < end && boundary(b)
}

// delivered records what the call delivered so far and keeps the tail.
func (c *argCall) delivered(s string, cap int) {
	c.recent = s
	if len(s) <= cap {
		return
	}
	cut := len(s) - cap
	for cut < len(s) && s[cut]&0xC0 == 0x80 { // not inside a UTF-8 sequence
		cut++
	}
	c.open = insideFrom(s, c.open, c.escaped, cut)
	c.escaped = s[cut-1] == '\\' && !escapedAt(s, cut-1, c.escaped)
	c.recent = s[cut:]
}

// insideFrom reports whether position pos of s lies inside a JSON string
// literal, given how s starts: open when s[0] lies inside one, escaped
// when s[0] is the second half of an escape.
func insideFrom(s string, open, escaped bool, pos int) bool {
	i := 0
	if escaped {
		i = 1
	}
	for ; i < pos; i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			open = !open
		}
	}
	return open
}

// charStart reports whether pos is where a character of the enclosing
// literal starts: not the second half of an escape, and not inside the
// hex run of a \u escape.
func charStart(s string, pos int, startEscaped bool) bool {
	if pos == 0 {
		return !startEscaped
	}
	if s[pos-1] == '\\' {
		return escapedAt(s, pos-1, startEscaped)
	}
	// The first hex digit of a \u escape follows the u.
	if pos >= 2 && s[pos-1] == 'u' && s[pos-2] == '\\' && !escapedAt(s, pos-2, startEscaped) {
		return false
	}
	if isHex(s[pos-1]) {
		i, k := pos-1, 0
		for i >= 0 && isHex(s[i]) && k < 4 {
			i, k = i-1, k+1
		}
		if i >= 1 && s[i] == 'u' && s[i-1] == '\\' && !escapedAt(s, i-1, startEscaped) && k < 4 {
			return false
		}
	}
	return true
}

// escapedAt reports whether the backslash at s[i] is itself escaped, by an
// odd number of backslashes before it. A run that reaches s[0] continues
// before the window when startEscaped is set: the escape intro there is
// part of it.
func escapedAt(s string, i int, startEscaped bool) bool {
	n := 0
	j := i - 1
	for ; j >= 0 && s[j] == '\\'; j-- {
		n++
	}
	if j < 0 && startEscaped {
		n++
	}
	return n%2 == 1
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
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
