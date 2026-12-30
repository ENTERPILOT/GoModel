package streaming

import "bytes"

// EventKind classifies a decoded SSE event for stream transformers.
type EventKind string

const (
	KindTextDelta      EventKind = "text_delta"
	KindToolCallDelta  EventKind = "tool_call_delta"
	KindReasoningDelta EventKind = "reasoning_delta"
	KindFinish         EventKind = "finish"
	KindUsage          EventKind = "usage"
	KindOther          EventKind = "other"
	// KindDone is the "data: [DONE]" sentinel that ends OpenAI-style streams.
	KindDone EventKind = "done"
)

// flushScope says which withheld windows an unheld event closes before it is
// delivered. Events without text that do not close a choice or output part
// (usage chunks, empty deltas, content-filter annotations) leave flushNone,
// so a pattern split across two deltas around them stays in one window.
type flushScope uint8

const (
	flushNone flushScope = iota
	flushChoice
	flushTextPart
	flushReasoningPart
	flushContentPart
	flushTextAndReasoning
	flushToolCall
	flushItem
)

// Event is one decoded SSE event in a canonical (chat or Responses) stream.
type Event struct {
	// Seq is the zero-based position of the event in the stream, counting
	// decoded events only (comments and blank blocks are not numbered).
	Seq  int
	Kind EventKind
	// Choice is the chat choice index; always 0 for Responses streams.
	Choice int
	// Call is the index of the tool call a tool-call delta belongs to: the
	// delta's tool_calls[].index in a chat stream, the output_index of the
	// function_call item in a Responses stream. 0 for other kinds.
	Call int
	// Tool is the name of the tool a tool-call delta belongs to, once the
	// stream has announced it. Empty for other kinds.
	Tool string
	// Text is the delta text for text and reasoning deltas, and the arguments
	// fragment carried by a tool call delta. Empty for other kinds.
	Text string
	// Overlap is the number of leading characters (runes) of Text that were
	// already shown in the previous event of this window (a choice's text,
	// or one of its tool calls' arguments). It is non-zero only for deltas
	// re-segmented under lookbehind, where consecutive windows overlap;
	// Text[Overlap:] is the new text.
	Overlap int
	// Final marks the last event of a window: its text is emitted in full
	// after the decision (its choice or output part finished, a delta of
	// another kind flushed the window, or the stream ended), so nothing of
	// it is withheld for a next event.
	Final bool
	// ClosesChoice marks a delta event whose chunk also carries the
	// finish_reason of its choice (a chat stream may end text and finish in
	// one chunk), so once it is emitted the choice needs no finish chunk
	// from Terminate. Cleared on a copy stripped of that member.
	ClosesChoice bool
	// flush names the withheld windows an unheld event closes before it is
	// delivered. Zero (flushNone) leaves every window intact.
	flush flushScope
	// item, part, and summary identify the Responses API output item and
	// content/summary part a delta or *.done event belongs to; zero for
	// chat streams.
	item    int
	part    int
	summary bool
	// Name is the SSE "event:" field. Empty for chat chunks.
	Name string
	// Data is the JSON payload, or the literal [DONE]. For events handed to a
	// Transformer it is only valid during the call; copy it to retain it.
	Data []byte
}

// Encode renders the event as SSE: "event: <name>\n" when Name is set,
// followed by one "data:" line per line of Data and a blank line.
func (e *Event) Encode() []byte {
	out := make([]byte, 0, len(e.Name)+len(e.Data)+16)
	return e.appendEncoded(out)
}

func (e *Event) appendEncoded(out []byte) []byte {
	if e.Name != "" {
		out = append(out, "event: "...)
		out = append(out, e.Name...)
		out = append(out, '\n')
	}
	data := e.Data
	for {
		idx := bytes.IndexByte(data, '\n')
		if idx == -1 {
			break
		}
		out = append(out, "data: "...)
		out = append(out, data[:idx]...)
		out = append(out, '\n')
		data = data[idx+1:]
	}
	out = append(out, "data: "...)
	out = append(out, data...)
	return append(out, '\n', '\n')
}

// RawEvent is one SSE block split off by EventScanner.
type RawEvent struct {
	// Name is the "event:" field, if any.
	Name string
	// Data joins the block's "data:" lines with "\n" (per the SSE spec). Nil
	// when the block carries no data field.
	Data []byte
	// Comment marks a block without a data field (a ":" comment, an id/retry
	// only block, or an empty block). Such blocks are relayed verbatim.
	Comment bool
	// Oversized marks a fragment of an event that exceeded MaxEventBytes; the
	// fragment is relayed unparsed and never decoded.
	Oversized bool
	// Raw holds the block's original bytes including its terminating blank
	// line (when one was seen), so pass-through can be byte-identical.
	Raw []byte
}

// EventScanner incrementally splits an SSE byte stream into events.
//
// Feed returns the events completed by the chunk; Flush returns the trailing
// partial block, if any, once the stream has ended. Slices in returned events
// alias the scanner's buffer or the fed chunk and are valid only until the
// next Feed or Flush call.
type EventScanner struct {
	// MaxEventBytes bounds one event's body. A larger event is relayed as
	// Oversized fragments and never parsed, whether it arrived complete in
	// one chunk or is still being buffered across chunks, so the limit does
	// not depend on upstream read boundaries. Zero selects 256 KiB.
	MaxEventBytes int
	// AnyLineEnding ends lines at CRLF, LF or a bare CR, every ending the SSE
	// specification allows, so a blank line ends an event whichever of them
	// frame it. Unset, events end at "\n\n" and "\r\n\r\n" only, the
	// framings providers send.
	AnyLineEnding bool

	pending    []byte
	discarding bool
	// tail keeps the last bytes already relayed while discarding so a
	// boundary split across chunks is still found.
	tail []byte
}

func (s *EventScanner) limit() int {
	if s.MaxEventBytes > 0 {
		return s.MaxEventBytes
	}
	return maxPendingEventBytes
}

// Feed consumes the next chunk of the stream and returns the completed events.
func (s *EventScanner) Feed(chunk []byte) []RawEvent {
	if len(chunk) == 0 {
		return nil
	}
	var events []RawEvent

	data := chunk
	aliased := false
	if s.discarding {
		idx, sepLen := s.joinedBoundary(s.tail, chunk)
		if idx == -1 {
			s.tail = joinedSuffix(s.tail, chunk, maxBoundaryTailBytes)
			return []RawEvent{{Oversized: true, Raw: chunk}}
		}
		end := dataOffsetAfterBoundary(len(s.tail), idx, sepLen)
		events = append(events, RawEvent{Oversized: true, Raw: chunk[:end]})
		s.discarding = false
		s.tail = nil
		data = chunk[end:]
	} else if len(s.pending) > 0 {
		s.pending = append(s.pending, chunk...)
		data = s.pending
		aliased = true
	}

	for len(data) > 0 {
		idx, sepLen := s.boundary(data)
		if idx == -1 {
			break
		}
		end := idx + sepLen
		if idx > s.limit() {
			events = append(events, RawEvent{Oversized: true, Raw: data[:end]})
		} else {
			events = append(events, s.parse(data[:end], data[:idx]))
		}
		data = data[end:]
	}

	switch {
	case len(data) == 0:
		s.pending = s.pending[:0]
	case len(data) > s.limit():
		events = append(events, RawEvent{Oversized: true, Raw: data})
		s.discarding = true
		s.tail = joinedSuffix(nil, data, maxBoundaryTailBytes)
		s.pending = s.pending[:0]
	case !aliased:
		s.pending = append(s.pending[:0], data...)
	case len(events) == 0:
		s.pending = data
	default:
		// Returned events alias the old buffer; leave it untouched.
		s.pending = append(make([]byte, 0, 2*len(data)), data...)
	}
	return events
}

// Flush returns the unterminated trailing block, if any, and resets the
// scanner. Call it once the upstream has ended.
func (s *EventScanner) Flush() []RawEvent {
	s.discarding = false
	s.tail = nil
	if len(s.pending) == 0 {
		return nil
	}
	block := s.pending
	s.pending = nil
	return []RawEvent{s.parse(block, bytes.TrimRight(block, "\r\n"))}
}

func (s *EventScanner) boundary(data []byte) (idx int, sepLen int) {
	if s.AnyLineEnding {
		return NextEventBoundaryAnyEOL(data)
	}
	return NextEventBoundary(data)
}

func (s *EventScanner) joinedBoundary(prefix, data []byte) (idx int, sepLen int) {
	if s.AnyLineEnding {
		return nextJoinedEventBoundaryAnyEOL(prefix, data)
	}
	return nextJoinedEventBoundary(prefix, data)
}

func (s *EventScanner) parse(raw, body []byte) RawEvent {
	if s.AnyLineEnding {
		return parseRawEventAnyEOL(raw, body)
	}
	return parseRawEvent(raw, body)
}

var (
	eventPrefix   = []byte("event:")
	commentPrefix = []byte(":")
)

// parseRawEvent parses one block. raw is the block including its boundary;
// body excludes the boundary.
func parseRawEvent(raw, body []byte) RawEvent {
	ev := RawEvent{Raw: raw}
	// Fast path: a single data line, the common shape for chat chunks.
	if bytes.IndexByte(body, '\n') == -1 {
		parseEventLine(&ev, body)
	} else {
		var dataLines [][]byte
		for len(body) > 0 {
			line := body
			rest := []byte(nil)
			if idx := bytes.IndexByte(body, '\n'); idx != -1 {
				line, rest = body[:idx], body[idx+1:]
			}
			if data, ok := ParseDataLine(line); ok {
				dataLines = append(dataLines, data)
			} else {
				parseEventLine(&ev, line)
			}
			body = rest
		}
		switch len(dataLines) {
		case 0:
		case 1:
			ev.Data = dataLines[0]
		default:
			ev.Data = bytes.Join(dataLines, []byte("\n"))
		}
	}
	ev.Comment = ev.Data == nil
	return ev
}

func parseEventLine(ev *RawEvent, line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	switch {
	case bytes.HasPrefix(line, dataPrefix):
		data, _ := ParseDataLine(line)
		ev.Data = data
	case bytes.HasPrefix(line, eventPrefix):
		name := bytes.TrimPrefix(line, eventPrefix)
		if len(name) > 0 && name[0] == ' ' {
			name = name[1:]
		}
		ev.Name = string(name)
	case bytes.HasPrefix(line, commentPrefix):
		// SSE comment: ignored for parsing, relayed via Raw.
	}
}
