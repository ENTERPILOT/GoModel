package server

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

const (
	// maxGuardLineBytes caps how much of one SSE line the completion guard
	// parses as JSON.
	maxGuardLineBytes = 64 * 1024
	// defaultGuardLineCap is the initial pooled line buffer capacity.
	defaultGuardLineCap = 4 * 1024
	// guardEdgeBytes is how much of each end of a longer line is kept to
	// classify it: a large final chat chunk or a response.completed event
	// that carries the whole response.
	guardEdgeBytes = 4 * 1024
)

var completionGuardLinePool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, defaultGuardLineCap)
		return &buf
	},
}

// Terminal markers of a payload too long to parse. Quotes escaped inside
// string content never match them.
var (
	longInBandError       = regexp.MustCompile(`^\{\s*"error"\s*:\s*\{`)
	longChatTerminal      = regexp.MustCompile(`"finish_reason"\s*:\s*"`)
	longResponsesTerminal = regexp.MustCompile(`"type"\s*:\s*"(?:response\.(?:completed|incomplete|failed|done)|error)"`)
)

type streamKind int

const (
	chatStream streamKind = iota + 1
	responsesStream
)

// streamKindForPath names the SSE dialect a route streams to the client, or
// 0 for routes the guard leaves alone. /v1/messages is converted from a chat
// stream after this point, so its converter reports truncation itself.
func streamKindForPath(path string) streamKind {
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		return chatStream
	case strings.HasSuffix(path, "/responses"):
		return responsesStream
	}
	return 0
}

// guardStreamCompletion makes a stream that stops before its terminal event
// end with an explicit error event in the route's dialect, instead of a
// silent EOF the client cannot tell from a complete answer. The upstream
// bytes pass through unchanged. After the error event, Read returns the read
// failure wrapped in streaming.ErrStreamIncomplete, so the truncation is
// recorded as a provider stream error.
func guardStreamCompletion(path string, stream io.ReadCloser) io.ReadCloser {
	kind := streamKindForPath(path)
	if kind == 0 || stream == nil {
		return stream
	}
	return &completionGuard{ReadCloser: stream, kind: kind}
}

type completionGuard struct {
	io.ReadCloser
	kind streamKind
	// line holds the current line, or only its first guardEdgeBytes once
	// longLine is set; tail then holds its last guardEdgeBytes.
	line       []byte
	linePooled *[]byte
	tail       []byte
	longLine   bool
	// Responses data fields are joined until the event boundary. Keep the
	// same bounded classification policy for oversized events as for lines.
	responseData    []byte
	responseHasData bool
	responseLong    bool
	completed       bool
	errEvent        []byte
	endErr          error
}

func (g *completionGuard) ensureLineBuffer() {
	if g.linePooled != nil || g.line != nil {
		return
	}
	pooled := completionGuardLinePool.Get().(*[]byte)
	g.linePooled = pooled
	g.line = (*pooled)[:0]
}

func (g *completionGuard) releaseBuffers() {
	if g.linePooled != nil {
		pooled := g.linePooled
		g.linePooled = nil
		if cap(g.line) > 0 && cap(g.line) <= maxGuardLineBytes {
			*pooled = g.line[:0]
		} else {
			*pooled = (*pooled)[:0]
		}
		completionGuardLinePool.Put(pooled)
	}
	g.line = nil
	g.tail = nil
	g.responseData = nil
}

func (g *completionGuard) Close() error {
	g.releaseBuffers()
	return g.ReadCloser.Close()
}

func (g *completionGuard) Read(p []byte) (int, error) {
	if g.endErr != nil {
		if len(g.errEvent) > 0 {
			n := copy(p, g.errEvent)
			g.errEvent = g.errEvent[n:]
			return n, nil
		}
		return 0, g.endErr
	}

	n, err := g.ReadCloser.Read(p)
	if n > 0 && !g.completed {
		g.observe(p[:n])
	}
	if err == nil || g.completed {
		return n, err
	}
	// A final line without its newline still counts.
	g.classifyLine()
	if g.kind == responsesStream && !g.completed {
		g.classifyResponsesEvent()
	}
	g.releaseBuffers()
	if g.completed {
		return n, err
	}
	g.endErr = streaming.IncompleteStreamError(err)
	g.errEvent = streamErrorEvent(g.kind)
	return n, nil
}

func (g *completionGuard) observe(chunk []byte) {
	for len(chunk) > 0 && !g.completed {
		idx := bytes.IndexByte(chunk, '\n')
		if idx == -1 {
			g.appendLine(chunk)
			return
		}
		g.appendLine(chunk[:idx])
		g.classifyLine()
		chunk = chunk[idx+1:]
	}
}

func (g *completionGuard) appendLine(part []byte) {
	if g.longLine {
		g.keepTail(part)
		return
	}
	g.ensureLineBuffer()
	if len(g.line)+len(part) <= maxGuardLineBytes {
		g.line = append(g.line, part...)
		return
	}
	// Too long to parse: keep only its first and last guardEdgeBytes.
	g.longLine = true
	g.tail = append(g.tail[:0], g.line...)
	g.keepTail(part)
	if len(g.line) < guardEdgeBytes {
		g.line = append(g.line, part[:min(len(part), guardEdgeBytes-len(g.line))]...)
	}
	g.line = g.line[:min(len(g.line), guardEdgeBytes)]
}

func (g *completionGuard) keepTail(part []byte) {
	g.tail = append(g.tail, part...)
	if extra := len(g.tail) - guardEdgeBytes; extra > 0 {
		g.tail = append(g.tail[:0], g.tail[extra:]...)
	}
}

func (g *completionGuard) classifyLine() {
	head, tail, long := g.line, g.tail, g.longLine
	g.line, g.tail, g.longLine = g.line[:0], g.tail[:0], false
	if g.kind == responsesStream {
		g.observeResponsesLine(head, long)
		return
	}
	payload, ok := bytes.CutPrefix(bytes.TrimSpace(head), []byte("data:"))
	if !ok {
		return
	}
	payload = bytes.TrimSpace(payload)
	if long {
		g.completed = isTerminalLongPayload(g.kind, payload, tail)
	} else {
		g.completed = isTerminalPayload(g.kind, payload)
	}
	if g.completed {
		g.releaseBuffers()
	}
}

// observeResponsesLine preserves an event's data fields until the blank line
// (or EOF), so neither partial JSON nor a terminal-looking first line can
// misclassify a multiline Responses event.
func (g *completionGuard) observeResponsesLine(line []byte, long bool) {
	if len(bytes.TrimSuffix(line, []byte("\r"))) == 0 {
		g.classifyResponsesEvent()
		return
	}
	payload, ok := streaming.ParseDataLine(line)
	if !ok || g.responseLong {
		return
	}
	if g.responseHasData {
		g.responseData = append(g.responseData, '\n')
	}
	g.responseHasData = true
	if long || len(g.responseData)+len(payload) > maxGuardLineBytes {
		g.responseLong = true
		pos := min(len(g.responseData), guardEdgeBytes)
		g.responseData = g.responseData[:pos]
		g.responseData = append(g.responseData, payload[:min(len(payload), guardEdgeBytes-pos)]...)
		return
	}
	g.responseData = append(g.responseData, payload...)
}

func (g *completionGuard) classifyResponsesEvent() {
	if !g.responseHasData {
		return
	}
	payload := bytes.Trim(g.responseData, " \t\r\n")
	if g.responseLong {
		g.completed = isTerminalLongPayload(g.kind, payload, nil)
	} else {
		g.completed = isTerminalPayload(g.kind, payload)
	}
	g.responseData = g.responseData[:0]
	g.responseHasData, g.responseLong = false, false
	if g.completed {
		g.releaseBuffers()
	}
}

// isTerminalPayload reports whether one SSE data payload ends the stream: the
// [DONE] marker, an in-band error (already relayed to the client), or the
// dialect's own terminal event.
func isTerminalPayload(kind streamKind, payload []byte) bool {
	if bytes.Equal(payload, []byte("[DONE]")) {
		return true
	}
	if len(payload) == 0 || payload[0] != '{' || !mayBeTerminal(kind, payload) {
		return false
	}
	return isTerminalObject(kind, payload)
}

// isTerminalObject parses a JSON object payload for an in-band error or the
// dialect's terminal event.
func isTerminalObject(kind streamKind, payload []byte) bool {
	if !gjson.ValidBytes(payload) {
		return false
	}
	if errMember := gjson.GetBytes(payload, "error"); errMember.Exists() && errMember.Type != gjson.Null {
		return true
	}
	switch kind {
	case chatStream:
		for _, reason := range gjson.GetBytes(payload, "choices.#.finish_reason").Array() {
			if reason.String() != "" {
				return true
			}
		}
	case responsesStream:
		switch gjson.GetBytes(payload, "type").String() {
		case "response.completed", "response.incomplete", "response.failed", "response.done", "error":
			return true
		}
	}
	return false
}

// Words mayBeTerminal looks for right after an opening quote. Each starts
// with a letter rather than the quote, so the search skips ahead on a byte
// that is rarer than quotes in JSON.
var (
	errorWord          = []byte(`error"`)
	finishReasonWord   = []byte(`finish_reason"`)
	responseTypePrefix = []byte(`response.`)
	// responsesTerminalSuffixes complete responseTypePrefix to the terminal
	// types isTerminalObject checks; "error" is errorWord.
	responsesTerminalSuffixes = [][]byte{
		[]byte(`completed"`),
		[]byte(`incomplete"`),
		[]byte(`failed"`),
		[]byte(`done"`),
	}
	// escapedASCII opens a \u escape of an ASCII character. gjson unescapes
	// keys and values before comparing them, so a payload spelling a marker
	// that way must not be ruled out by a literal match.
	escapedASCII = []byte(`\u00`)
)

// mayBeTerminal is a byte scan that rules out most content chunks before
// isTerminalObject parses them: it reports false only when no quoted
// "error", non-null "finish_reason" member (chat) or terminal event type
// (Responses) appears anywhere. A match nested in another object or quoted
// inside content is a false positive and falls through to the full parse.
func mayBeTerminal(kind streamKind, payload []byte) bool {
	if bytes.Contains(payload, escapedASCII) || nextQuoted(payload, errorWord, 0) >= 0 {
		return true
	}
	switch kind {
	case chatStream:
		for end := nextQuoted(payload, finishReasonWord, 0); end >= 0; end = nextQuoted(payload, finishReasonWord, end) {
			if hasNonNullValue(payload[end:]) {
				return true
			}
		}
	case responsesStream:
		for end := nextQuoted(payload, responseTypePrefix, 0); end >= 0; end = nextQuoted(payload, responseTypePrefix, end) {
			for _, suffix := range responsesTerminalSuffixes {
				if bytes.HasPrefix(payload[end:], suffix) {
					return true
				}
			}
		}
	}
	return false
}

// nextQuoted returns the end of the first word in s, at or after from, that
// directly follows a quote, or -1.
func nextQuoted(s, word []byte, from int) int {
	for {
		i := bytes.Index(s[from:], word)
		if i < 0 {
			return -1
		}
		i += from
		if i > 0 && s[i-1] == '"' {
			return i + len(word)
		}
		from = i + 1
	}
}

// hasNonNullValue reports whether rest, the bytes after a quoted key, holds a
// member value other than null. gjson renders any other finish_reason value,
// string or not, as non-empty text.
func hasNonNullValue(rest []byte) bool {
	rest = trimJSONSpace(rest)
	if len(rest) == 0 || rest[0] != ':' {
		return false
	}
	value := trimJSONSpace(rest[1:])
	return len(value) > 0 && value[0] != 'n'
}

func trimJSONSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n') {
		b = b[1:]
	}
	return b
}

// isTerminalLongPayload classifies a payload too long to parse from its
// first bytes (head) and last bytes (tail): an in-band error opens with its
// error member, a Responses event names its type before the response it
// carries, and a chat chunk's finish_reason follows its long delta.
func isTerminalLongPayload(kind streamKind, head, tail []byte) bool {
	if longInBandError.Match(head) {
		return true
	}
	switch kind {
	case chatStream:
		return longChatTerminal.Match(tail)
	case responsesStream:
		return longResponsesTerminal.Match(head)
	}
	return false
}

// streamErrorEvent is the dialect's error event for a truncated stream. The
// message stays generic: the underlying read error can name upstream hosts.
func streamErrorEvent(kind streamKind) []byte {
	message := streaming.ErrStreamIncomplete.Error()
	var out bytes.Buffer
	out.WriteString("\n")
	var payload any
	if kind == responsesStream {
		out.WriteString("event: error\n")
		payload = map[string]any{"type": "error", "code": "stream_incomplete", "message": message, "param": nil}
	} else {
		payload = map[string]any{"error": map[string]any{
			"type": string(core.ErrorTypeProvider), "message": message, "param": nil, "code": "stream_incomplete",
		}}
	}
	body, _ := json.Marshal(payload)
	out.WriteString("data: ")
	out.Write(body)
	out.WriteString("\n\n")
	return out.Bytes()
}
