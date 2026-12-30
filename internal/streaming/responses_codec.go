package streaming

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-json"
)

// responsesEventView decodes the members of a Responses API stream event the
// codec classifies on.
type responsesEventView struct {
	Type           string          `json:"type"`
	Delta          string          `json:"delta"`
	OutputIndex    int             `json:"output_index"`
	ContentIndex   int             `json:"content_index"`
	SummaryIndex   int             `json:"summary_index"`
	SequenceNumber *int            `json:"sequence_number"`
	Item           json.RawMessage `json:"item"`
	Response       *struct {
		ID        string `json:"id"`
		Model     string `json:"model"`
		Provider  string `json:"provider"`
		CreatedAt int64  `json:"created_at"`
	} `json:"response"`
}

// responsesItem tracks an output item announced by response.output_item.added
// so a cut stream can close it.
type responsesItem struct {
	index    int
	id       string
	itemType string
	// name is the tool name of a function_call item.
	name      string
	raw       json.RawMessage
	text      strings.Builder
	arguments strings.Builder
	// argsOpen says an arguments delta was decoded for the item, so the
	// events restating its arguments are rewritten to what was emitted
	// even when that is nothing.
	argsOpen     bool
	contentIndex int
	partOpen     bool
	done         bool
	// parts and summaries hold the text emitted into each content part
	// (output_text, reasoning_text) and reasoning summary part, so the
	// events that restate a part's full text can be rewritten to match.
	parts     map[int]*strings.Builder
	summaries map[int]*strings.Builder
}

func (item *responsesItem) part(index int) *strings.Builder {
	if item.parts == nil {
		item.parts = map[int]*strings.Builder{}
	}
	if b := item.parts[index]; b != nil {
		return b
	}
	b := &strings.Builder{}
	item.parts[index] = b
	return b
}

func (item *responsesItem) summary(index int) *strings.Builder {
	if item.summaries == nil {
		item.summaries = map[int]*strings.Builder{}
	}
	if b := item.summaries[index]; b != nil {
		return b
	}
	b := &strings.Builder{}
	item.summaries[index] = b
	return b
}

type responsesCodec struct {
	id, model, provider string
	createdAt           int64
	seq                 int
	// out is the next outgoing sequence_number while renumbering, and
	// renumbering says the codec, not the upstream, numbers the events the
	// client sees. See Renumber.
	out         int
	renumbering bool
	items       map[int]*responsesItem
	order       []int
}

// ResponsesCodec returns a codec for Responses API event streams.
func ResponsesCodec() Codec {
	return &responsesCodec{items: make(map[int]*responsesItem)}
}

func (c *responsesCodec) Decode(raw RawEvent, seq int) Event {
	if raw.Comment || raw.Oversized || !jsonObject(raw.Data) {
		return decodeOther(raw, seq)
	}
	var view responsesEventView
	if err := json.Unmarshal(raw.Data, &view); err != nil {
		return decodeOther(raw, seq)
	}
	c.remember(&view)

	ev := Event{Seq: seq, Kind: KindOther, Name: raw.Name, Data: raw.Data}
	switch view.Type {
	case "response.output_text.delta":
		ev.Kind, ev.Text = KindTextDelta, view.Delta
		ev.item, ev.part = view.OutputIndex, view.ContentIndex
	case "response.reasoning_text.delta":
		ev.Kind, ev.Text = KindReasoningDelta, view.Delta
		ev.item, ev.part = view.OutputIndex, view.ContentIndex
	case "response.reasoning_summary_text.delta":
		ev.Kind, ev.Text = KindReasoningDelta, view.Delta
		ev.item, ev.part, ev.summary = view.OutputIndex, view.SummaryIndex, true
	case "response.function_call_arguments.delta":
		ev.Kind, ev.Text, ev.Call, ev.item = KindToolCallDelta, view.Delta, view.OutputIndex, view.OutputIndex
		if item := c.items[view.OutputIndex]; item != nil {
			ev.Tool = item.name
		}
	case "response.completed", "response.incomplete", "response.failed":
		ev.Kind = KindFinish
	case "response.done":
		ev.flush = flushChoice
	case "response.output_text.done":
		ev.item, ev.part, ev.flush = view.OutputIndex, view.ContentIndex, flushTextPart
	case "response.reasoning_text.done":
		ev.item, ev.part, ev.flush = view.OutputIndex, view.ContentIndex, flushReasoningPart
	case "response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
		ev.item, ev.part, ev.summary, ev.flush = view.OutputIndex, view.SummaryIndex, true, flushReasoningPart
	case "response.function_call_arguments.done":
		ev.Call, ev.item, ev.flush = view.OutputIndex, view.OutputIndex, flushToolCall
	case "response.content_part.done":
		ev.item, ev.part, ev.flush = view.OutputIndex, view.ContentIndex, flushContentPart
	case "response.content_part.added", "response.reasoning_summary_part.added",
		"response.refusal.delta", "response.refusal.done", "response.output_item.added":
		ev.flush = flushTextAndReasoning
	case "response.output_item.done":
		ev.Call, ev.item, ev.flush = view.OutputIndex, view.OutputIndex, flushItem
	}
	return ev
}

// BeginRenumber puts the codec in renumbering mode.
func (c *responsesCodec) BeginRenumber() { c.renumbering = true }

// Renumber stamps the next outgoing sequence_number on an event about to
// reach the client, so a stream that drops, merges, splits or injects events
// still delivers 0..N without gaps. An event that arrived without a number
// gets one; an event whose number is already the right one is left untouched
// (ok is false), which keeps an unedited pass-through byte identical.
func (c *responsesCodec) Renumber(ev Event) (Event, bool) {
	if ev.Kind == KindDone || !jsonObject(ev.Data) {
		return ev, false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(ev.Data, &top); err != nil {
		return ev, false
	}
	next := c.nextSeq()
	if current, err := strconv.Atoi(string(bytes.TrimSpace(top["sequence_number"]))); err == nil && current == next {
		return ev, false
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return ev, false
	}
	top["sequence_number"] = encoded
	data, err := json.Marshal(top)
	if err != nil {
		return ev, false
	}
	ev.Data = data
	return ev, true
}

// nextSeq returns the number the next emitted event carries: the outgoing
// count while renumbering, and otherwise one past the highest number seen
// upstream.
func (c *responsesCodec) nextSeq() int {
	if c.renumbering {
		n := c.out
		c.out++
		return n
	}
	n := c.seq
	c.seq++
	return n
}

func (c *responsesCodec) remember(view *responsesEventView) {
	if view.SequenceNumber != nil && *view.SequenceNumber >= c.seq {
		c.seq = *view.SequenceNumber + 1
	}
	if resp := view.Response; resp != nil {
		if resp.ID != "" {
			c.id = resp.ID
		}
		if resp.Model != "" {
			c.model = resp.Model
		}
		if resp.Provider != "" {
			c.provider = resp.Provider
		}
		if resp.CreatedAt != 0 {
			c.createdAt = resp.CreatedAt
		}
	}
	switch view.Type {
	case "response.output_text.delta", "response.reasoning_text.delta":
		c.openPart(view.OutputIndex, view.ContentIndex, false)
	case "response.reasoning_summary_text.delta":
		c.openPart(view.OutputIndex, view.SummaryIndex, true)
	case "response.function_call_arguments.delta":
		if item := c.items[view.OutputIndex]; item != nil {
			item.argsOpen = true
		}
	}
}

// openPart starts tracking the part of the text delta just decoded, before
// any of its text is emitted. A part whose every delta is dropped or
// replaced with nothing then still has an (empty) emitted text, so the
// events that restate it are rewritten instead of relaying the original.
func (c *responsesCodec) openPart(outputIndex, partIndex int, summary bool) {
	item := c.items[outputIndex]
	if item == nil {
		return
	}
	if summary {
		item.summary(partIndex)
		return
	}
	item.part(partIndex)
}

// Track follows the output items the client has seen and the text emitted
// into them.
func (c *responsesCodec) Track(ev Event) {
	switch ev.Kind {
	case KindTextDelta:
		if item := c.items[ev.item]; item != nil {
			item.text.WriteString(ev.Text)
			item.part(ev.part).WriteString(ev.Text)
		}
		return
	case KindReasoningDelta:
		if item := c.items[ev.item]; item != nil {
			if ev.summary {
				item.summary(ev.part).WriteString(ev.Text)
			} else {
				item.part(ev.part).WriteString(ev.Text)
			}
		}
		return
	case KindToolCallDelta:
		// The event names its item: a window flushed by a later item's
		// delta must not be credited to that later item.
		if item := c.items[ev.Call]; item != nil {
			item.arguments.WriteString(ev.Text)
		}
		return
	case KindOther:
	default:
		return
	}
	if !isResponsesStructuralEvent(ev) {
		return
	}
	var view responsesEventView
	if err := json.Unmarshal(ev.Data, &view); err != nil {
		return
	}
	switch view.Type {
	case "response.output_item.added":
		item := &responsesItem{index: view.OutputIndex, raw: append(json.RawMessage(nil), view.Item...)}
		var head struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Name string `json:"name"`
		}
		_ = json.Unmarshal(view.Item, &head)
		item.id, item.itemType, item.name = head.ID, head.Type, head.Name
		if _, seen := c.items[view.OutputIndex]; !seen {
			c.order = append(c.order, view.OutputIndex)
		}
		c.items[view.OutputIndex] = item
	case "response.output_item.done":
		if item := c.items[view.OutputIndex]; item != nil {
			item.done = true
		}
	case "response.content_part.added":
		if item := c.items[view.OutputIndex]; item != nil {
			item.partOpen, item.contentIndex = true, view.ContentIndex
		}
	case "response.content_part.done":
		if item := c.items[view.OutputIndex]; item != nil {
			item.partOpen = false
		}
	}
}

func (c *responsesCodec) RewriteText(ev Event, text string) (Event, error) {
	if !isDelta(ev.Kind) {
		return ev, ErrNotTextEvent
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(ev.Data, &top); err != nil {
		return ev, fmt.Errorf("streaming: decode responses event: %w", err)
	}
	encoded, err := json.Marshal(text)
	if err != nil {
		return ev, err
	}
	top["delta"] = encoded
	data, err := json.Marshal(top)
	if err != nil {
		return ev, err
	}
	ev.Text = text
	ev.Data = data
	return ev, nil
}

// StripTerminal is a no-op: a Responses text delta carries no per-choice
// terminal members. A re-segmented delta is renumbered on its way out, so it
// does not repeat the sequence_number of the chunk it was rendered from.
func (c *responsesCodec) StripTerminal(ev Event) (Event, bool) { return ev, false }

// Split is a no-op: a Responses event carries one delta.
func (c *responsesCodec) Split(RawEvent) []RawEvent { return nil }

// Restate rewrites the events that repeat streamed text (the *.done events
// of a part or item and the terminal response.* event) so their text is
// what was emitted after transformation. An event whose text already
// matches is returned unchanged.
func (c *responsesCodec) Restate(ev Event) (Event, bool) {
	if (ev.Kind != KindOther && ev.Kind != KindFinish) || !jsonObject(ev.Data) || !isResponsesRestatingEvent(ev) {
		return ev, false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(ev.Data, &top); err != nil {
		return ev, false
	}
	var view responsesEventView
	if err := json.Unmarshal(ev.Data, &view); err != nil {
		return ev, false
	}
	changed := false
	switch view.Type {
	case "response.output_text.done", "response.reasoning_text.done":
		changed = c.restateText(top, "text", view.OutputIndex, view.ContentIndex, false)
	case "response.reasoning_summary_text.done":
		changed = c.restateText(top, "text", view.OutputIndex, view.SummaryIndex, true)
	case "response.function_call_arguments.done":
		changed = c.restateArguments(top, c.items[view.OutputIndex])
	case "response.content_part.done":
		changed = c.restateNested(top, "part", func(part map[string]json.RawMessage) bool {
			return c.restateText(part, "text", view.OutputIndex, view.ContentIndex, false)
		})
	case "response.reasoning_summary_part.done":
		changed = c.restateNested(top, "part", func(part map[string]json.RawMessage) bool {
			return c.restateText(part, "text", view.OutputIndex, view.SummaryIndex, true)
		})
	case "response.output_item.done":
		changed = c.restateNested(top, "item", func(item map[string]json.RawMessage) bool {
			return c.restateItem(item, c.items[view.OutputIndex])
		})
	case "response.completed", "response.incomplete", "response.failed":
		changed = c.restateNested(top, "response", c.restateOutput)
	}
	if !changed {
		return ev, false
	}
	data, err := json.Marshal(top)
	if err != nil {
		return ev, false
	}
	ev.Data = data
	return ev, true
}

// restateText sets obj[key] to the emitted text of the part when one was
// tracked and differs.
func (c *responsesCodec) restateText(obj map[string]json.RawMessage, key string, output, part int, summary bool) bool {
	item := c.items[output]
	if item == nil {
		return false
	}
	var b *strings.Builder
	if summary {
		b = item.summaries[part]
	} else {
		b = item.parts[part]
	}
	if b == nil {
		return false
	}
	if current, ok := jsonStringOf(obj[key]); ok && current == b.String() {
		return false
	}
	encoded, err := json.Marshal(b.String())
	if err != nil {
		return false
	}
	obj[key] = encoded
	return true
}

// restateArguments sets obj["arguments"] to the emitted arguments of a
// function-call item when deltas were tracked for it and they differ.
func (c *responsesCodec) restateArguments(obj map[string]json.RawMessage, item *responsesItem) bool {
	if item == nil || !item.argsOpen {
		return false
	}
	if current, ok := jsonStringOf(obj["arguments"]); ok && current == item.arguments.String() {
		return false
	}
	encoded, err := json.Marshal(item.arguments.String())
	if err != nil {
		return false
	}
	obj["arguments"] = encoded
	return true
}

// restateNested decodes obj[key] as an object, lets fn edit it, and writes
// it back when fn reports a change.
func (c *responsesCodec) restateNested(obj map[string]json.RawMessage, key string, fn func(map[string]json.RawMessage) bool) bool {
	raw, ok := obj[key]
	if !ok || !jsonObject(raw) {
		return false
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(raw, &nested); err != nil || !fn(nested) {
		return false
	}
	encoded, err := json.Marshal(nested)
	if err != nil {
		return false
	}
	obj[key] = encoded
	return true
}

// restateItem rewrites the content parts and reasoning summaries of an
// output item object to the text emitted into them.
func (c *responsesCodec) restateItem(obj map[string]json.RawMessage, item *responsesItem) bool {
	if item == nil {
		return false
	}
	changed := c.restateArguments(obj, item)
	for _, member := range []struct {
		key     string
		emitted map[int]*strings.Builder
	}{{"content", item.parts}, {"summary", item.summaries}} {
		raw, ok := obj[member.key]
		if !ok || len(member.emitted) == 0 || len(raw) == 0 || raw[0] != '[' {
			continue
		}
		var entries []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil {
			continue
		}
		entryChanged := false
		for i, entry := range entries {
			b := member.emitted[i]
			if b == nil {
				continue
			}
			if current, ok := jsonStringOf(entry["text"]); !ok || current == b.String() {
				continue
			}
			encoded, err := json.Marshal(b.String())
			if err != nil {
				continue
			}
			entry["text"] = encoded
			entryChanged = true
		}
		if !entryChanged {
			continue
		}
		encoded, err := json.Marshal(entries)
		if err != nil {
			continue
		}
		obj[member.key] = encoded
		changed = true
	}
	return changed
}

// restateOutput rewrites the items of a terminal response object, matched
// to the tracked items by id and otherwise by position.
func (c *responsesCodec) restateOutput(resp map[string]json.RawMessage) bool {
	raw, ok := resp["output"]
	if !ok || len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return false
	}
	changed := false
	for pos, entry := range entries {
		item := c.items[pos]
		if id, ok := jsonStringOf(entry["id"]); ok && id != "" {
			for _, candidate := range c.items {
				if candidate.id == id {
					item = candidate
					break
				}
			}
		}
		if c.restateItem(entry, item) {
			changed = true
		}
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		return false
	}
	resp["output"] = encoded
	return true
}

// isResponsesRestatingEvent reports whether ev may restate streamed text,
// from its event name when present and otherwise from a byte scan.
func isResponsesRestatingEvent(ev Event) bool {
	if ev.Name != "" {
		return strings.HasSuffix(ev.Name, ".done") || ev.Name == "response.completed" || ev.Name == "response.incomplete" || ev.Name == "response.failed"
	}
	return bytes.Contains(ev.Data, []byte(`.done"`)) || bytes.Contains(ev.Data, []byte(`"response.completed"`)) ||
		bytes.Contains(ev.Data, []byte(`"response.incomplete"`)) || bytes.Contains(ev.Data, []byte(`"response.failed"`))
}

// emit appends one event with the next sequence_number.
func (c *responsesCodec) emit(out [][]byte, name string, payload map[string]any) [][]byte {
	payload["type"] = name
	payload["sequence_number"] = c.nextSeq()
	encoded, err := encodeJSONEvent(name, payload)
	if err != nil {
		return out
	}
	return append(out, encoded)
}

// Terminate ends a Responses stream: an optional final text delta, the
// closing events of every open output item, response.incomplete (or
// response.failed when ErrorCode is set) with the output seen so far, and
// [DONE].
func (c *responsesCodec) Terminate(t Termination) [][]byte {
	var out [][]byte
	status := "incomplete"
	if t.ErrorCode != "" {
		status = "failed"
	}
	if t.Text != "" {
		out = c.emitFinalText(out, t.Text)
	}
	output := make([]any, 0, len(c.order))
	for _, index := range c.order {
		item := c.items[index]
		out = c.closeItem(out, item, status)
		output = append(output, c.itemObject(item, status))
	}
	createdAt := c.createdAt
	if createdAt == 0 {
		createdAt = time.Now().Unix()
	}
	response := map[string]any{
		"id":         c.id,
		"object":     "response",
		"created_at": createdAt,
		"model":      c.model,
		"provider":   c.provider,
		"status":     status,
		"output":     output,
	}
	if t.Usage != nil {
		response["usage"] = t.Usage
	}
	name := "response.incomplete"
	if t.ErrorCode != "" {
		name = "response.failed"
		response["error"] = map[string]any{"code": t.ErrorCode, "message": t.ErrorMessage}
	} else {
		response["incomplete_details"] = map[string]any{"reason": t.finishReason()}
	}
	out = c.emit(out, name, map[string]any{"response": response})
	return append(out, doneEventBytes)
}

// emitFinalText writes text into the open message item, opening a new one
// when none is open.
func (c *responsesCodec) emitFinalText(out [][]byte, text string) [][]byte {
	var item *responsesItem
	for _, v := range slices.Backward(c.order) {
		if candidate := c.items[v]; candidate.itemType == "message" && !candidate.done {
			item = candidate
			break
		}
	}
	if item == nil {
		index := 0
		if n := len(c.order); n > 0 {
			index = c.order[n-1] + 1
		}
		item = &responsesItem{index: index, id: fmt.Sprintf("msg_%s_%d", c.id, index), itemType: "message"}
		c.items[index] = item
		c.order = append(c.order, index)
		out = c.emit(out, "response.output_item.added", map[string]any{
			"output_index": index,
			"item":         c.itemObject(item, "in_progress"),
		})
	}
	if !item.partOpen {
		item.partOpen = true
		out = c.emit(out, "response.content_part.added", map[string]any{
			"item_id":       item.id,
			"output_index":  item.index,
			"content_index": item.contentIndex,
			"part":          map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
		})
	}
	item.text.WriteString(text)
	return c.emit(out, "response.output_text.delta", map[string]any{
		"item_id":       item.id,
		"output_index":  item.index,
		"content_index": item.contentIndex,
		"delta":         text,
	})
}

func (c *responsesCodec) closeItem(out [][]byte, item *responsesItem, status string) [][]byte {
	if item.done {
		return out
	}
	item.done = true
	switch item.itemType {
	case "message":
		if item.partOpen {
			out = c.emit(out, "response.output_text.done", map[string]any{
				"item_id":       item.id,
				"output_index":  item.index,
				"content_index": item.contentIndex,
				"text":          item.text.String(),
			})
			out = c.emit(out, "response.content_part.done", map[string]any{
				"item_id":       item.id,
				"output_index":  item.index,
				"content_index": item.contentIndex,
				"part":          map[string]any{"type": "output_text", "text": item.text.String(), "annotations": []any{}},
			})
		}
	case "function_call":
		out = c.emit(out, "response.function_call_arguments.done", map[string]any{
			"item_id":      item.id,
			"output_index": item.index,
			"arguments":    item.arguments.String(),
		})
	}
	return c.emit(out, "response.output_item.done", map[string]any{
		"output_index": item.index,
		"item":         c.itemObject(item, status),
	})
}

// itemObject rebuilds the output item from the added event plus the text or
// arguments accumulated since.
func (c *responsesCodec) itemObject(item *responsesItem, status string) map[string]any {
	obj := map[string]any{}
	if len(item.raw) > 0 {
		_ = json.Unmarshal(item.raw, &obj)
	}
	obj["id"] = item.id
	obj["type"] = item.itemType
	obj["status"] = status
	switch item.itemType {
	case "message":
		obj["role"] = "assistant"
		if _, ok := obj["content"]; !ok || item.text.Len() > 0 {
			obj["content"] = []any{map[string]any{"type": "output_text", "text": item.text.String(), "annotations": []any{}}}
		}
	case "function_call":
		if item.arguments.Len() > 0 {
			obj["arguments"] = item.arguments.String()
		}
	}
	return obj
}

// isResponsesStructuralEvent reports whether ev may open or close an output
// item or content part, from its event name when present and otherwise
// from a byte scan, so Track decodes only those.
func isResponsesStructuralEvent(ev Event) bool {
	if ev.Name != "" {
		return strings.HasPrefix(ev.Name, "response.output_item.") || strings.HasPrefix(ev.Name, "response.content_part.")
	}
	return bytes.Contains(ev.Data, []byte(`"response.output_item.`)) || bytes.Contains(ev.Data, []byte(`"response.content_part.`))
}
