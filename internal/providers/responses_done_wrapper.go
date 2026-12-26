package providers

import (
	"bytes"
	"io"

	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/streaming"
)

var responsesDoneMarker = []byte("data: [DONE]\n\n")

// responsesDoneLines are the spellings of the terminal marker line. SSE allows
// the field name with or without a space before the value.
var responsesDoneLines = [][]byte{[]byte("data: [DONE]"), []byte("data:[DONE]")}

var responsesCompletionPatterns = [][]byte{
	[]byte(`response.completed"`),
	[]byte(`response.done"`),
	[]byte(`response.incomplete"`),
}

// EnsureResponsesDone normalizes Responses API streams so clients always receive
// a terminal data: [DONE] marker when the upstream stream reaches a completed
// Responses event but closes at EOF before sending the final marker.
func EnsureResponsesDone(stream io.ReadCloser) io.ReadCloser {
	if stream == nil {
		return nil
	}

	return &responsesDoneWrapper{
		ReadCloser:                 stream,
		atEventBoundary:            true,
		currentLineAtEventBoundary: true,
	}
}

type responsesDoneWrapper struct {
	io.ReadCloser
	lineBuf                    []byte
	lineOversized              bool
	pending                    []byte
	sawDone                    bool
	eventData                  []byte
	eventHasData               bool
	eventOversized             bool
	completedEventReadyForDone bool
	atEventBoundary            bool
	currentLineAtEventBoundary bool
	emitted                    bool
}

func (w *responsesDoneWrapper) Read(p []byte) (int, error) {
	if len(w.pending) > 0 {
		n := copy(p, w.pending)
		w.pending = w.pending[n:]
		if len(w.pending) == 0 {
			w.emitted = true
		}
		return n, nil
	}

	if w.emitted {
		return 0, io.EOF
	}

	n, err := w.ReadCloser.Read(p)
	if n > 0 {
		w.trackStream(p[:n])
	}

	if err == io.EOF {
		if w.sawDone {
			if n > 0 {
				return n, nil
			}
			return 0, io.EOF
		}

		missingSuffix := w.synthesizeDoneSuffix()
		if len(missingSuffix) == 0 {
			// The upstream has ended. Do not reprocess a final data line
			// on the caller's next Read when EOF arrived with bytes.
			w.emitted = true
			if n > 0 {
				return n, nil
			}
			return 0, io.EOF
		}

		if n > 0 {
			w.pending = append(w.pending[:0], missingSuffix...)
			return n, nil
		}

		n = copy(p, missingSuffix)
		if n < len(missingSuffix) {
			w.pending = append(w.pending[:0], missingSuffix[n:]...)
			return n, nil
		}

		w.emitted = true
		return n, nil
	}

	return n, err
}

func (w *responsesDoneWrapper) trackStream(data []byte) {
	start := 0
	for i, b := range data {
		if b != '\n' {
			continue
		}

		w.appendLinePart(data[start:i])
		if w.lineOversized {
			w.discardEventData()
			w.completedEventReadyForDone = false
			w.atEventBoundary = false
			w.lineOversized = false
		} else {
			w.processLine(w.lineBuf)
		}
		if cap(w.lineBuf) > 64*1024 {
			w.lineBuf = nil
		} else {
			w.lineBuf = w.lineBuf[:0]
		}
		start = i + 1
		w.currentLineAtEventBoundary = w.atEventBoundary
	}

	if start < len(data) {
		w.appendLinePart(data[start:])
	}
}

func (w *responsesDoneWrapper) appendLinePart(part []byte) {
	if w.lineOversized {
		return
	}
	if len(part) > streaming.MaxObservedEventBytes-len(w.lineBuf) {
		w.lineBuf = nil
		w.lineOversized = true
		return
	}
	w.lineBuf = append(w.lineBuf, part...)
}

func (w *responsesDoneWrapper) processLine(line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		if w.eventHasData {
			w.completedEventReadyForDone = !w.eventOversized && isCompletedEventData(w.eventData)
		}
		if cap(w.eventData) > 64*1024 {
			w.eventData = nil
		} else {
			w.eventData = w.eventData[:0]
		}
		w.eventHasData = false
		w.eventOversized = false
		w.atEventBoundary = true
		return
	}

	isDone := w.currentLineAtEventBoundary && isDoneLine(line)
	if w.completedEventReadyForDone && !isDone {
		w.completedEventReadyForDone = false
	}

	if isDone {
		w.sawDone = true
	}

	if data, ok := streaming.ParseDataLine(line); ok {
		w.appendEventData(data)
	}

	w.atEventBoundary = false
}

func (w *responsesDoneWrapper) synthesizeDoneSuffix() []byte {
	if w.sawDone || w.lineOversized || w.eventOversized {
		return nil
	}

	if len(w.lineBuf) == 0 {
		if w.eventHasData && isCompletedEventData(w.eventData) {
			return append([]byte{'\n'}, responsesDoneMarker...)
		}
	} else if data, ok := streaming.ParseDataLine(w.lineBuf); ok {
		w.appendEventData(data)
		if isCompletedEventData(w.eventData) {
			return append([]byte("\n\n"), responsesDoneMarker...)
		}
	}

	if !w.completedEventReadyForDone {
		return nil
	}

	if len(w.lineBuf) == 0 {
		if w.atEventBoundary {
			return append([]byte(nil), responsesDoneMarker...)
		}
		return nil
	}

	if !w.currentLineAtEventBoundary {
		return nil
	}

	rest, ok := doneLineRemainder(w.lineBuf)
	if !ok {
		return nil
	}

	suffix := append([]byte(nil), rest...)
	suffix = append(suffix, '\n', '\n')
	return suffix
}

func isDoneLine(line []byte) bool {
	for _, done := range responsesDoneLines {
		if bytes.Equal(line, done) {
			return true
		}
	}

	return false
}

// doneLineRemainder returns what a truncated terminal marker line still lacks.
func doneLineRemainder(line []byte) ([]byte, bool) {
	for _, done := range responsesDoneLines {
		if bytes.HasPrefix(done, line) {
			return done[len(line):], true
		}
	}

	return nil, false
}

// appendEventData joins data fields exactly as the SSE event parser does.
// Beyond the shared event limit, pass bytes through without synthesizing DONE
// from an unvalidated event. A following event can still complete the stream.
func (w *responsesDoneWrapper) appendEventData(data []byte) {
	if w.eventOversized {
		return
	}
	separator := 0
	if w.eventHasData {
		separator = 1
	}
	if len(data) > streaming.MaxObservedEventBytes-len(w.eventData)-separator {
		w.discardEventData()
		return
	}
	if separator > 0 {
		w.eventData = append(w.eventData, '\n')
	}
	w.eventData = append(w.eventData, data...)
	w.eventHasData = true
}

func (w *responsesDoneWrapper) discardEventData() {
	w.eventData = nil
	w.eventHasData = true
	w.eventOversized = true
}

func isCompletedEventData(payload []byte) bool {
	payload = bytes.Trim(payload, " \t\r\n")
	// Most deltas cannot terminate a stream. Only validate potential terminal
	// events, including JSON-escaped spellings of the event type.
	candidate := bytes.Contains(payload, []byte(`\u00`))
	for _, pattern := range responsesCompletionPatterns {
		if bytes.Contains(payload, pattern) {
			candidate = true
			break
		}
	}
	// A truncated JSON event or a nested metadata field with a terminal-looking
	// type is not a reason to synthesize DONE: it would hide a premature EOF.
	if !candidate || !gjson.ValidBytes(payload) {
		return false
	}
	switch gjson.GetBytes(payload, "type").String() {
	case "response.completed", "response.done", "response.incomplete":
		return true
	default:
		return false
	}
}
