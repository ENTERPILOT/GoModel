package anthropicapi

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"io"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

// pendingContent is the content of one chat chunk that arrived while a
// tool_use block was still streaming its arguments.
type pendingEvent struct {
	// thinking is the reasoning text of the chunk.
	thinking string
	// text is the answer text of the chunk.
	text string
	// replay is the Anthropic replay state that came with the chunk.
	replay json.RawMessage
	// call is a tool-call delta that arrived while another tool block was
	// still open. The call is rendered when the open block can be closed.
	call *chatToolCallDelta
}

// chatChunk is the subset of an OpenAI chat.completion.chunk consumed by the
// stream converter.
type chatChunk struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	// Error is an upstream failure reported inside the stream
	// (data: {"error": {...}}).
	Error   *upstreamStreamError `json:"error"`
	Choices []struct {
		Delta struct {
			Content          string              `json:"content"`
			ReasoningContent string              `json:"reasoning_content"`
			Reasoning        string              `json:"reasoning"`
			StopSequence     string              `json:"stop_sequence"`
			ToolCalls        []chatToolCallDelta `json:"tool_calls"`
			// ExtraContent is provider replay state for the turn so far;
			// Anthropic thinking signatures arrive here.
			ExtraContent json.RawMessage `json:"extra_content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

// upstreamStreamError is the error object an OpenAI-compatible upstream sends
// in place of a chunk when it fails mid-stream.
type upstreamStreamError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	// Code names the failure when Type is generic: Anthropic and
	// Responses-bridged streams send "provider_error" or "server_error" with
	// the upstream's own name here. Some upstreams send a number instead.
	Code any `json:"code"`
}

type chatToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	// ExtraContent is provider replay state on the first delta of a tool call.
	ExtraContent json.RawMessage `json:"extra_content"`
}

type chatUsage struct {
	PromptTokens             int                       `json:"prompt_tokens"`
	CompletionTokens         int                       `json:"completion_tokens"`
	CacheCreationInputTokens int                       `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int                       `json:"cache_read_input_tokens"`
	PromptTokensDetails      *core.PromptTokensDetails `json:"prompt_tokens_details"`
}

// blockDeltaEvent is a content_block_delta event. It and blockStopEvent are
// the events sent once per token or block, so they are encoded from structs
// in the member order Anthropic's API uses; the once-per-stream events stay
// maps.
type blockDeltaEvent struct {
	Type  string     `json:"type"`
	Index int        `json:"index"`
	Delta blockDelta `json:"delta"`
}

// blockDelta is the delta of a content_block_delta event. Exactly one member
// besides Type is set, and callers send a delta only for a non-empty value,
// so omitempty never drops the member a delta type requires.
type blockDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	Signature   string `json:"signature,omitempty"`
}

type blockStopEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

// NewStreamConverter wraps an OpenAI-style chat completion SSE stream and emits
// the equivalent Anthropic Messages SSE event sequence. The returned reader
// owns body and closes it on Close.
//
// inputTokensEstimate seeds message_start's usage.input_tokens: the Anthropic
// contract reports input tokens at stream start, but the OpenAI upstream only
// delivers usage in the final chunk, so a heuristic estimate is the best
// available value there. The authoritative usage still arrives in
// message_delta, which SDK accumulators prefer.
func NewStreamConverter(body io.ReadCloser, model string, inputTokensEstimate int) io.ReadCloser {
	return &streamConverter{
		reader:        bufio.NewReader(body),
		body:          body,
		model:         model,
		buffer:        streaming.NewStreamBuffer(1024),
		toolBlock:     make(map[int]int),
		inputEstimate: inputTokensEstimate,
	}
}

// streamConverter is an io.ReadCloser that converts a chat SSE stream into an
// Anthropic Messages SSE stream. It is single-reader and must not be shared.
type streamConverter struct {
	reader *bufio.Reader
	body   io.ReadCloser
	buffer streaming.StreamBuffer
	model  string

	started      bool
	blockOpen    bool
	blockType    string
	curIndex     int
	nextIndex    int
	toolBlock    map[int]int
	stopReason   string
	stopSequence string
	// pending holds content that arrived while a tool_use block was still
	// open. Anthropic streams one content block at a time, so neither content
	// nor another tool call can open a block of its own yet, and the open
	// tool_use block must not close before its arguments are complete. The
	// pending items are flushed once the upstream finishes the turn.
	pending []pendingEvent
	// thinkingSeen counts the thinking blocks already rendered from the
	// cumulative replay state, so a later chunk repeating them adds nothing.
	thinkingSeen  int
	inputEstimate int
	usage         chatUsage
	finalized     bool
	closed        bool
	// endErr is what Read returns once a stream that stopped early has
	// emitted its error event.
	endErr error
	// upstreamErr is the error the upstream reported mid-stream, if any; it
	// becomes the error event instead of the generic incomplete-stream one.
	upstreamErr *upstreamStreamError
	// deltaEvent is the scratch value emitDelta encodes from.
	deltaEvent blockDeltaEvent
}

// finish ends the converted stream when the upstream stops reading. An
// upstream that signalled completion ([DONE] or a finish_reason) ends with
// message_stop, even when the connection fails after that; one that stopped
// early ends with an error event instead, so a truncated answer is not
// presented as a finished turn.
func (sc *streamConverter) finish(err error) {
	if sc.finalized {
		return
	}
	// An error the upstream reported fails the turn even after a finish:
	// the stream broke, so it must not end as a completed message.
	if sc.stopReason != "" && sc.upstreamErr == nil {
		sc.finalize()
		return
	}
	sc.flushPending()
	sc.finalized = true
	errType, message := "api_error", streaming.ErrStreamIncomplete.Error()
	if upstream := sc.upstreamErr; upstream != nil && strings.TrimSpace(upstream.Message) != "" {
		errType, message = upstreamErrorType(upstream), upstream.Message
		err = fmt.Errorf("upstream error: %s", upstream.Message)
	}
	sc.endErr = streaming.IncompleteStreamError(err)
	sc.emit("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": message},
	})
}

// upstreamErrorType maps an OpenAI-style error onto the nearest Anthropic
// error type.
func upstreamErrorType(upstream *upstreamStreamError) string {
	code, _ := upstream.Code.(string)
	if strings.HasPrefix(upstream.Type, "rate_limit") || strings.HasPrefix(code, "rate_limit") {
		return "rate_limit_error"
	}
	return anthropicErrorType(&core.GatewayError{Type: core.ErrorType(upstream.Type)})
}

func (sc *streamConverter) Read(p []byte) (int, error) {
	if sc.buffer.Len() > 0 {
		return sc.buffer.Read(p), nil
	}
	// End-of-stream is signalled by io.EOF only. Ownership of the underlying
	// stream stays with Close so observers (request log, usage) still fire on
	// OnStreamClose; Read must never mark the converter closed.
	if sc.finalized || sc.closed {
		if sc.endErr != nil {
			return 0, sc.endErr
		}
		return 0, io.EOF
	}

	for {
		line, err := sc.reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if done := sc.consumeLine(line); done {
				if sc.upstreamErr != nil {
					// [DONE] after an upstream error still ends the
					// turn as failed.
					sc.finish(nil)
				} else {
					sc.finalize()
				}
			}
		}
		if err != nil {
			sc.finish(err)
			if sc.buffer.Len() > 0 {
				return sc.buffer.Read(p), nil
			}
			return 0, sc.endErr
		}
		if sc.buffer.Len() > 0 {
			return sc.buffer.Read(p), nil
		}
		if sc.finalized {
			return 0, io.EOF
		}
	}
}

func (sc *streamConverter) Close() error {
	if sc.closed {
		return nil
	}
	sc.closed = true
	sc.buffer.Release()
	return sc.body.Close()
}

// consumeLine parses a single SSE line. It returns true when the stream's
// terminal [DONE] sentinel is seen.
func (sc *streamConverter) consumeLine(line []byte) (done bool) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if bytes.Equal(payload, []byte("[DONE]")) {
		return true
	}
	var chunk chatChunk
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return false
	}
	sc.handleChunk(&chunk)
	return false
}

func (sc *streamConverter) handleChunk(chunk *chatChunk) {
	if chunk.Error != nil {
		sc.upstreamErr = chunk.Error
		return
	}
	sc.ensureStarted(chunk.ID, chunk.Model)
	if chunk.Usage != nil {
		sc.usage = *chunk.Usage
	}
	for _, choice := range chunk.Choices {
		// "reasoning_content" wins over "reasoning" (Groq, OpenRouter), the
		// same precedence the streaming codec applies.
		thinking := cmp.Or(choice.Delta.ReasoningContent, choice.Delta.Reasoning)
		sc.addContent(thinking, choice.Delta.Content, choice.Delta.ExtraContent)
		for _, call := range choice.Delta.ToolCalls {
			sc.handleToolCall(call)
		}
		if choice.Delta.StopSequence != "" {
			sc.stopSequence = choice.Delta.StopSequence
		}
		if choice.FinishReason != "" {
			sc.stopReason = stopReasonFromFinish(choice.FinishReason, len(sc.toolBlock) > 0)
			// The turn ends here, so no further tool arguments arrive
			// and the content held back while they streamed is
			// rendered.
			sc.flushPending()
		}
	}
}

// addContent renders the content of one chat chunk: the reasoning text as an
// Anthropic thinking block, the replay state as a signature, and the answer
// text as a text block.
//
// While a tool_use block is still streaming its arguments the whole chunk is
// held back. Anthropic streams one content block at a time, so the chunk
// cannot open a block of its own yet, and the tool_use block must not close
// before its arguments are complete: a later argument delta would then land
// on a stopped block index.
func (sc *streamConverter) addContent(thinking, text string, replay json.RawMessage) {
	if thinking == "" && text == "" && len(replay) == 0 {
		return
	}
	if sc.blockOpen && sc.blockType == "tool_use" {
		sc.pending = append(sc.pending, pendingEvent{thinking: thinking, text: text, replay: replay})
		return
	}
	sc.renderContent(thinking, text, replay)
}

// renderContent renders one chunk's content in the order Anthropic expects:
// the thinking block first, its signature next, the answer text last.
func (sc *streamConverter) renderContent(thinking, text string, replay json.RawMessage) {
	if thinking != "" {
		sc.ensureBlock("thinking")
		sc.emitDelta(sc.curIndex, blockDelta{Type: "thinking_delta", Thinking: thinking})
	}
	sc.handleThinkingReplay(replay)
	if text != "" {
		sc.ensureBlock("text")
		sc.emitDelta(sc.curIndex, blockDelta{Type: "text_delta", Text: text})
	}
}

// flushPending renders the content that arrived while a tool_use block was
// streaming its arguments. It runs once the tool call has no more arguments
// to deliver, so the tool_use block can close and the held content opens its
// own blocks.
func (sc *streamConverter) flushPending() {
	if len(sc.pending) == 0 {
		return
	}
	pending := sc.pending
	sc.pending = nil
	sc.closeBlock()
	// Each queued tool call must render contiguously: content queued between
	// two of its argument fragments would close its block, and the later
	// fragment would then target a stopped index. Group every queued fragment
	// for a call in one pass, in arrival order, and render the gathered run
	// before any intervening content.
	fragments := make(map[int][]chatToolCallDelta, len(pending))
	for _, item := range pending {
		if item.call != nil {
			fragments[item.call.Index] = append(fragments[item.call.Index], *item.call)
		}
	}
	rendered := make(map[int]bool, len(fragments))
	for _, item := range pending {
		if item.call == nil {
			sc.renderContent(item.thinking, item.text, item.replay)
			continue
		}
		index := item.call.Index
		if rendered[index] {
			continue
		}
		rendered[index] = true
		for _, fragment := range fragments[index] {
			sc.renderToolCall(fragment)
		}
	}
}

// handleThinkingReplay renders the Anthropic thinking blocks a chunk carries
// as replay state. A signed thinking block is closed by writing its
// signature_delta into the block already open from the reasoning deltas; a
// redacted block has no deltas at all and is emitted whole. The gateway's own
// extra_content member never reaches the client here: the Anthropic dialect
// has native fields for both.
func (sc *streamConverter) handleThinkingReplay(raw json.RawMessage) {
	vendor := core.KeepExtraContentVendor(raw, core.ExtraContentVendorAnthropic)
	if len(vendor) == 0 {
		return
	}
	var extra struct {
		Anthropic struct {
			ThinkingBlocks []ResponseContentBlock `json:"thinking_blocks"`
		} `json:"anthropic"`
	}
	if err := json.Unmarshal(vendor, &extra); err != nil {
		return
	}
	blocks := extra.Anthropic.ThinkingBlocks
	if len(blocks) <= sc.thinkingSeen {
		return
	}
	for _, block := range blocks[sc.thinkingSeen:] {
		switch block.Type {
		case "redacted_thinking":
			sc.closeBlock()
			sc.openBlock("redacted_thinking", map[string]any{"type": "redacted_thinking", "data": block.Data})
			sc.closeBlock()
		default:
			if block.Signature == nil || *block.Signature == "" {
				continue
			}
			sc.ensureBlock("thinking")
			sc.emitDelta(sc.curIndex, blockDelta{Type: "signature_delta", Signature: *block.Signature})
			sc.closeBlock()
		}
	}
	sc.thinkingSeen = len(blocks)
}

func (sc *streamConverter) handleToolCall(call chatToolCallDelta) {
	if sc.blockOpen && sc.blockType == "tool_use" {
		index, seen := sc.toolBlock[call.Index]
		if !seen || index != sc.curIndex {
			if call.ID == "" && call.Function.Name == "" && call.Function.Arguments == "" &&
				(len(bytes.TrimSpace(call.ExtraContent)) == 0 || core.IsJSONNull(call.ExtraContent)) {
				return
			}
			sc.pending = append(sc.pending, pendingEvent{call: &call})
			return
		}
		if call.Function.Arguments == "" {
			return
		}
		sc.emitDelta(index, blockDelta{Type: "input_json_delta", PartialJSON: call.Function.Arguments})
		return
	}
	sc.renderToolCall(call)
}

func (sc *streamConverter) renderToolCall(call chatToolCallDelta) {
	index, seen := sc.toolBlock[call.Index]
	if !seen {
		sc.closeBlock()
		block := map[string]any{
			"type":  "tool_use",
			"id":    call.ID,
			"name":  call.Function.Name,
			"input": map[string]any{},
		}
		if extra := bytes.TrimSpace(call.ExtraContent); len(extra) > 0 && !core.IsJSONNull(extra) {
			block[core.ExtraContentField] = json.RawMessage(extra)
		}
		sc.openBlock("tool_use", block)
		sc.toolBlock[call.Index] = sc.curIndex
		index = sc.curIndex
	}
	if call.Function.Arguments == "" {
		return
	}
	sc.emitDelta(index, blockDelta{Type: "input_json_delta", PartialJSON: call.Function.Arguments})
}

// ensureBlock opens a text or thinking content block, closing any block of a
// different type that is currently open.
func (sc *streamConverter) ensureBlock(blockType string) {
	if sc.blockOpen && sc.blockType == blockType {
		return
	}
	sc.closeBlock()
	contentBlock := map[string]any{"type": blockType}
	if blockType == "thinking" {
		contentBlock["thinking"] = ""
		// Anthropic opens a thinking block with an empty signature and fills it
		// with a signature_delta; a provider that never signs its reasoning
		// simply leaves it empty, so the block still matches the schema.
		contentBlock["signature"] = ""
	} else {
		contentBlock["text"] = ""
	}
	sc.openBlock(blockType, contentBlock)
}

func (sc *streamConverter) openBlock(blockType string, contentBlock map[string]any) {
	sc.curIndex = sc.nextIndex
	sc.nextIndex++
	sc.blockOpen = true
	sc.blockType = blockType
	sc.emit("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         sc.curIndex,
		"content_block": contentBlock,
	})
}

func (sc *streamConverter) closeBlock() {
	if !sc.blockOpen {
		return
	}
	sc.blockOpen = false
	sc.emit("content_block_stop", &blockStopEvent{Type: "content_block_stop", Index: sc.curIndex})
}

func (sc *streamConverter) ensureStarted(id, model string) {
	if sc.started {
		return
	}
	sc.started = true
	msgID := normalizeMessageID(id)
	if msgID == "" {
		msgID = "msg_stream"
	}
	if model == "" {
		model = sc.model
	}
	sc.emit("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            msgID,
			"type":          "message",
			"role":          "assistant",
			"model":         model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": sc.inputEstimate, "output_tokens": 0},
		},
	})
}

// finalize emits the closing message_delta and message_stop events exactly once.
func (sc *streamConverter) finalize() {
	if sc.finalized {
		return
	}
	sc.finalized = true
	sc.ensureStarted("", "")
	// Content held back while a tool call streamed its arguments still
	// belongs to the turn, so it is rendered before the message ends. It is
	// flushed BEFORE the block is closed: the flush opens the block of the
	// held content, and that block needs its own close.
	sc.flushPending()
	sc.closeBlock()

	stopReason := sc.stopReason
	if stopReason == "" {
		stopReason = "end_turn"
	}
	var stopSequence any
	if sc.stopSequence != "" && stopReason == "end_turn" {
		stopReason = "stop_sequence"
		stopSequence = sc.stopSequence
	}
	sc.emit("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": stopSequence},
		"usage": sc.usagePayload(),
	})
	sc.emit("message_stop", map[string]any{"type": "message_stop"})
}

// usagePayload renders the stream's final usage for message_delta in the
// Anthropic shape (see anthropicUsage). input_tokens is present only once the
// upstream reported a prompt count, so the message_start estimate stands until
// then.
func (sc *streamConverter) usagePayload() map[string]any {
	usage := anthropicUsage(sc.usage.PromptTokens, sc.usage.CompletionTokens,
		sc.usage.CacheReadInputTokens, sc.usage.CacheCreationInputTokens, sc.usage.PromptTokensDetails)
	payload := map[string]any{"output_tokens": usage.OutputTokens}
	if sc.usage.PromptTokens > 0 {
		payload["input_tokens"] = usage.InputTokens
	}
	if usage.CacheReadInputTokens > 0 {
		payload["cache_read_input_tokens"] = usage.CacheReadInputTokens
	}
	if usage.CacheCreationInputTokens > 0 {
		payload["cache_creation_input_tokens"] = usage.CacheCreationInputTokens
	}
	return payload
}

// emitDelta appends a content_block_delta event for the block at index. It
// reuses one event value per stream, so a delta costs no allocation beyond
// its encoding.
func (sc *streamConverter) emitDelta(index int, delta blockDelta) {
	sc.deltaEvent = blockDeltaEvent{Type: "content_block_delta", Index: index, Delta: delta}
	sc.emit("content_block_delta", &sc.deltaEvent)
}

// emit appends a complete Anthropic SSE event to the output buffer.
func (sc *streamConverter) emit(eventType string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	sc.buffer.AppendString("event: ")
	sc.buffer.AppendString(eventType)
	sc.buffer.AppendString("\ndata: ")
	sc.buffer.AppendBytes(data)
	sc.buffer.AppendString("\n\n")
}
