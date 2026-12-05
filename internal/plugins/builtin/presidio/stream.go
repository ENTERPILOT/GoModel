package presidio

import (
	"context"
	"strconv"
	"strings"
	"sync"

	"github.com/enterpilot/gomodel/pluginapi"
)

// StreamPolicy transforms text in flight for anonymize and warn, in chunks
// of stream_chunk characters with stream_lookbehind of overlap, and
// buffers the whole stream for block and respond and for unmapped block
// and warn, so the decision is taken on the assembled completion before
// anything reaches the client.
func (p *Plugin) StreamPolicy() pluginapi.StreamPolicy {
	switch {
	case p.action == ActionBlock, p.action == ActionRespond, p.unmapped == UnmappedBlock, p.unmapped == UnmappedWarn:
		return pluginapi.StreamPolicy{Mode: pluginapi.StreamBuffer}
	default:
		return pluginapi.StreamPolicy{Mode: pluginapi.StreamTransform, LookbehindChars: p.lookbehind, MinChunkChars: p.streamChunk}
	}
}

// OnStreamEvent analyzes each text or tool-call argument window, rewrites
// it for anonymize, puts restorable values back, and cuts the stream when a
// blocking entity type appears. Reasoning windows are not analyzed: they
// only get values back, unless signed, which keeps them as they are; under
// the Responses API they are kept as they are and only counted. Under a
// buffering policy every event passes; OnResponse decides.
func (p *Plugin) OnStreamEvent(ctx context.Context, x *pluginapi.Exchange, ev *pluginapi.StreamEvent) (pluginapi.StreamDecision, error) {
	if ev == nil || x == nil || ev.Text == "" {
		return pluginapi.Pass(), nil
	}
	// Before anything passes, analyzed or not: a scope mismatch is a
	// configuration error, and nothing of the request may reach the
	// client before its block, nor may an analyzer failure answered
	// first hand the request to fail_mode instead of the block.
	m, err := p.mapping(x)
	if isScopeMismatch(err) {
		return pluginapi.Terminate(p.scopeBlock(err)), nil
	}
	if err != nil {
		return pluginapi.StreamDecision{}, err
	}
	if ev.Kind == pluginapi.EventReasoningDelta && (!restoresReasoning(x) || !p.restore || ev.Signed) {
		// Reasoning no rewrite touches — a Responses client replays it as
		// it is, a restore is off, or the provider signed it: its
		// placeholders are only counted when the stream ends, so the reply
		// stays out of the response cache.
		p.keepReasoning(x, ev, m)
		return pluginapi.Pass(), nil
	}
	if p.action == ActionBlock || p.action == ActionRespond {
		return pluginapi.Pass(), nil
	}
	restore := p.restore
	var spans []span
	switch ev.Kind {
	case pluginapi.EventReasoningDelta: // reasoning no rewrite touches left above
	case pluginapi.EventToolCallDelta, pluginapi.EventTextDelta:
		if ev.Kind == pluginapi.EventToolCallDelta {
			restore = restore && p.restoresTool(ev.Tool)
		}
		if spans, err = p.analyze(ctx, ev.Text, runeBytes(ev.Text, ev.Overlap), x.Meta.RequestID); err != nil {
			return pluginapi.StreamDecision{}, err
		}
	default:
		return pluginapi.Pass(), nil
	}
	rep := p.streamReport(x)
	m.reserve(ev.Text)
	window := ev.Kind == pluginapi.EventToolCallDelta
	out := p.rewriteOne(ev.Text, spans, unit{choice: ev.Choice}, grant{}, restore, m, rep, pass{json: window, window: window, requestID: x.Meta.RequestID})
	if rep.blocked != "" {
		return pluginapi.Terminate(p.enforcement.Reject(CodeBlocked, rep.detail())), nil
	}
	if out == ev.Text {
		// Nothing changed: a placeholder may still straddle two windows,
		// which no window counts — the tail of the last one is kept and
		// both are read together.
		p.countAcross(x, ev, m, rep)
		return pluginapi.Pass(), nil
	}
	// Rewritten: the end of what was written out is the tail, so a
	// placeholder that begins after a rewritten entity is read with the
	// next window too.
	p.keepTail(x, ev, out)
	return pluginapi.Replace(out), nil
}

// OnStreamEnd reports what the stream contained: a warning when the action
// is warn and something was found, otherwise the counts.
func (p *Plugin) OnStreamEnd(_ context.Context, x *pluginapi.Exchange) (pluginapi.Decision, error) {
	if x == nil {
		return pluginapi.Allow(), nil
	}
	rep := p.streamReport(x)
	if v, ok := x.Values.Get(p.key + ":reasoning"); ok {
		if r, ok := v.(*reasoningKept); ok {
			m, err := p.mapping(x)
			if isScopeMismatch(err) {
				return p.scopeBlock(err), nil
			}
			if err != nil {
				return pluginapi.Decision{}, err
			}
			n := 0
			for _, text := range r.texts() {
				n += m.format.countIn(text, false)
			}
			rep.mu.Lock()
			rep.left += n
			rep.mu.Unlock()
		}
	}
	return p.decide(rep), nil
}

// reasoningCap bounds the reasoning a stream keeps per choice to count the
// placeholders it retains (the builder may reach twice that before it is
// cut back); beyond it the beginning is counted once and dropped, and the
// cut never falls into an unterminated opening of the placeholder format
// that lies within reasoningCarry before it.
const (
	reasoningCap   = 64 << 10
	reasoningCarry = 512
)

// reasoningKept is the reasoning a Responses stream delivered per choice,
// in the Exchange's Values: counted once when the stream ends, because a
// window of it may cut a placeholder in two and stream_lookbehind may be 0.
func (p *Plugin) reasoningKept(x *pluginapi.Exchange) *reasoningKept {
	if x.Values == nil {
		return nil // a host without a Values bag: nothing is kept, nothing counted
	}
	v, _ := x.Values.Get(p.key + ":reasoning")
	r, _ := v.(*reasoningKept)
	if r == nil {
		r = &reasoningKept{}
		x.Values.Set(p.key+":reasoning", r)
	}
	return r
}

func (p *Plugin) keepReasoning(x *pluginapi.Exchange, ev *pluginapi.StreamEvent, m *mapping) {
	r := p.reasoningKept(x)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byChoice == nil {
		r.byChoice = map[int]*strings.Builder{}
	}
	b := r.byChoice[ev.Choice]
	if b == nil {
		b = &strings.Builder{}
		r.byChoice[ev.Choice] = b
	}
	// What the host shows again as overlap is already in the builder;
	// appending it a second time would cut a placeholder in two.
	b.WriteString(ev.Text[runeBytes(ev.Text, ev.Overlap):])
	// The builder grows to twice the cap and is then cut back to it, so
	// the copy happens once per cap bytes, not once per small delta.
	if b.Len() > 2*reasoningCap {
		s := b.String()
		// The beginning goes, after one count of it. The cut never
		// splits an unterminated opening of the format — in any of its
		// spellings — within reasoningCarry of it: the rest of that
		// placeholder may come with the next delta.
		cut := s[:len(s)-reasoningCap]
		straddles := false
		if m.format.open != "" {
			if i := lastSpelling(cut, m.format.openings); i >= 0 && !hasSpelling(cut[i:], m.format.closings) {
				if len(cut)-i <= reasoningCarry {
					cut = cut[:i]
				} else {
					straddles = true // longer than the carry: counted as kept
				}
			}
		}
		n := m.format.countIn(cut, false)
		if straddles {
			n++
		}
		if rep := p.streamReport(x); rep != nil {
			rep.mu.Lock()
			rep.left += n
			rep.mu.Unlock()
		}
		b.Reset()
		b.WriteString(s[len(cut):])
	}
}

// windowTail bounds what a stream keeps of a window's end to read a
// placeholder that straddles two windows; one longer than that is still
// lost for the count.
const windowTail = 4096

type streamTails struct {
	mu   sync.Mutex
	tail map[string]string
}

func (p *Plugin) tails(x *pluginapi.Exchange) *streamTails {
	if x.Values == nil {
		return nil
	}
	key := p.key + ":tails"
	if v, ok := x.Values.Get(key); ok {
		if t, ok := v.(*streamTails); ok {
			return t
		}
	}
	t := &streamTails{tail: map[string]string{}}
	x.Values.Set(key, t)
	return t
}

func tailKey(ev *pluginapi.StreamEvent) string {
	return string(ev.Kind) + "/" + strconv.Itoa(ev.Choice) + "/" + strconv.Itoa(ev.Call)
}

// countAcross counts the placeholders in the tail of the window before
// and this one, without the overlap the host shows again. The count is
// for the cache only — a placeholder whole in the tail counts twice.
func (p *Plugin) countAcross(x *pluginapi.Exchange, ev *pluginapi.StreamEvent, m *mapping, rep *report) {
	t := p.tails(x)
	if t == nil {
		return
	}
	k := tailKey(ev)
	t.mu.Lock()
	before := t.tail[k]
	t.mu.Unlock()
	combined := before + ev.Text[runeBytes(ev.Text, ev.Overlap):]
	if n := m.format.countIn(combined, ev.Kind == pluginapi.EventToolCallDelta); n > 0 {
		rep.mu.Lock()
		rep.left += n
		rep.mu.Unlock()
	}
	if len(combined) > windowTail {
		combined = combined[len(combined)-windowTail:]
	}
	t.mu.Lock()
	t.tail[k] = combined
	t.mu.Unlock()
}

// keepTail keeps the end of a rewritten window: the host shows the tail
// of what was written out as the next window's overlap, so the next
// window's new text continues it.
func (p *Plugin) keepTail(x *pluginapi.Exchange, ev *pluginapi.StreamEvent, out string) {
	t := p.tails(x)
	if t == nil {
		return
	}
	if len(out) > windowTail {
		out = out[len(out)-windowTail:]
	}
	t.mu.Lock()
	t.tail[tailKey(ev)] = out
	t.mu.Unlock()
}

// reasoningKept appends per choice; the string is only built when the
// stream ends, so many small deltas do not copy the whole text each time.
type reasoningKept struct {
	mu       sync.Mutex
	byChoice map[int]*strings.Builder
}

func (r *reasoningKept) texts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.byChoice))
	for _, b := range r.byChoice {
		out = append(out, b.String())
	}
	return out
}

func (p *Plugin) streamReport(x *pluginapi.Exchange) *report {
	if x.Values == nil {
		return newReport()
	}
	key := p.key + ":stream"
	if v, ok := x.Values.Get(key); ok {
		if rep, ok := v.(*report); ok {
			return rep
		}
	}
	rep := newReport()
	x.Values.Set(key, rep)
	return rep
}
