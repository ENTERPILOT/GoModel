package chatgpt

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"sort"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

// maxSSEEventBytes bounds the assembled SSE event, including multiline data.
// Reasoning summaries and encrypted reasoning blobs can be large.
const maxSSEEventBytes = 8 << 20

// collapseResponsesStream reads a Responses SSE stream and returns the response
// object carried by its terminal event. The Codex backend streams only, so this
// is how GoModel answers a non-streaming /v1/responses call against it.
//
// The backend's terminal event carries an empty output list; the items arrive
// only as response.output_item.done events, so those fill it in.
//
// Only a terminal lifecycle event produces a response. A stream that stops
// early — a dropped connection, or an `error` event — is an error rather than
// the last in-progress envelope, which would otherwise be served as an empty
// but successful answer.
func collapseResponsesStream(stream io.Reader) (*core.ResponsesResponse, error) {
	scanner := bufio.NewScanner(stream)
	// Include room for CRLF; the assembled event-body limit is enforced
	// separately so a partially delivered delimiter cannot change it.
	scanner.Buffer(make([]byte, 0, 64<<10), maxSSEEventBytes+2)
	searched := 0
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		// Scanner supplies the same pending line until we advance. Search
		// only bytes not already examined, even on a long fragmented line.
		if idx := bytes.IndexAny(data[searched:], "\r\n"); idx >= 0 {
			end := searched + idx + 1
			if data[end-1] == '\r' {
				// A blank line already ends the event; a later LF would
				// only be another empty line. Don't wait for it.
				if end == len(data) && !atEOF && end > 1 {
					// Revisit a data-line CR to distinguish split CRLF.
					searched = end - 1
					return 0, nil, nil
				}
				if end < len(data) && data[end] == '\n' {
					end++
				}
			}
			searched = 0
			return end, data[:end], nil
		}
		searched = len(data)
		if atEOF && len(data) > 0 {
			searched = 0
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	var items []indexedOutputItem
	consume := func(data []byte) (*core.ResponsesResponse, error) {
		data = bytes.Trim(data, " \t\r\n")
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			return nil, nil
		}
		var event struct {
			Type        string                    `json:"type"`
			Message     string                    `json:"message"`
			Response    *core.ResponsesResponse   `json:"response"`
			OutputIndex int                       `json:"output_index"`
			Item        *core.ResponsesOutputItem `json:"item"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return nil, nil
		}
		switch event.Type {
		case "response.output_item.done":
			if event.Item != nil {
				items = append(items, indexedOutputItem{index: event.OutputIndex, item: *event.Item})
			}
		// The three terminal lifecycle events all carry the full object.
		// failed and incomplete are reported to the caller as a normal
		// response whose status says so, matching what the Responses API
		// returns for a non-streaming call.
		case "response.completed", "response.failed", "response.incomplete":
			if event.Response == nil {
				return nil, core.NewEmptyProviderResponseError("chatgpt")
			}
			if len(event.Response.Output) == 0 && len(items) > 0 {
				event.Response.Output = streamedOutput(items)
			}
			return event.Response, nil
		case "error":
			message := event.Message
			if message == "" {
				message = "upstream reported a stream error"
			}
			return nil, core.NewProviderError("chatgpt", http.StatusBadGateway, message, nil)
		}
		return nil, nil
	}
	var eventData []byte
	hasData := false
	bodyBytes, previousEnding := 0, 0
	tooLarge := func() error {
		return core.NewProviderError("chatgpt", http.StatusBadGateway,
			"response stream event exceeds size limit", nil)
	}
	for scanner.Scan() {
		raw := scanner.Bytes()
		line := bytes.TrimSuffix(bytes.TrimSuffix(raw, []byte("\n")), []byte("\r"))
		if len(line) == 0 {
			if response, err := consume(eventData); response != nil || err != nil {
				return response, err
			}
			if cap(eventData) > 64<<10 {
				eventData = nil
			} else {
				eventData = eventData[:0]
			}
			hasData, bodyBytes, previousEnding = false, 0, 0
			continue
		}
		// The previous line ending belongs to the event body only when
		// another nonblank line follows it. Neither separator line ending
		// counts toward the event-body limit.
		if len(line) > maxSSEEventBytes-bodyBytes-previousEnding {
			return nil, tooLarge()
		}
		bodyBytes += previousEnding + len(line)
		previousEnding = len(raw) - len(line)
		if payload, ok := streaming.ParseDataLine(line); ok {
			if hasData {
				eventData = append(eventData, '\n')
			}
			eventData = append(eventData, payload...)
			hasData = true
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, tooLarge()
		}
		return nil, core.NewProviderError("chatgpt", http.StatusBadGateway,
			"failed to read response stream: "+err.Error(), err)
	}
	// Some providers omit the final blank line before closing.
	if response, err := consume(eventData); response != nil || err != nil {
		return response, err
	}
	return nil, core.NewProviderError("chatgpt", http.StatusBadGateway,
		"response stream ended before completion", nil)
}

// indexedOutputItem is one finished output item and its position in the
// response's output list.
type indexedOutputItem struct {
	index int
	item  core.ResponsesOutputItem
}

// streamedOutput orders the streamed output items by their output_index.
func streamedOutput(items []indexedOutputItem) []core.ResponsesOutputItem {
	sort.SliceStable(items, func(i, j int) bool { return items[i].index < items[j].index })
	output := make([]core.ResponsesOutputItem, len(items))
	for i, entry := range items {
		output[i] = entry.item
	}
	return output
}
