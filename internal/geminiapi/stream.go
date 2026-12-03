package geminiapi

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

// chatChunk is the subset of an OpenAI chat.completion.chunk SSE payload
// consumed by the Gemini stream converter.
type chatChunk struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Choices []chatChoice    `json:"choices"`
	Usage   *chatUsage      `json:"usage"`
	Error   json.RawMessage `json:"error"`
}

type chatChoice struct {
	Index        int       `json:"index"`
	Delta        chatDelta `json:"delta"`
	FinishReason string    `json:"finish_reason"`
}

type chatDelta struct {
	Role             string              `json:"role"`
	Content          string              `json:"content"`
	ReasoningContent string              `json:"reasoning_content"`
	Reasoning        string              `json:"reasoning"`
	ToolCalls        []chatToolCallDelta `json:"tool_calls"`
	// ExtraContent is provider replay state for the turn so far; a Gemini
	// text turn's thought signature arrives here.
	ExtraContent json.RawMessage `json:"extra_content"`
}

type chatToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content"`
}

type chatUsage struct {
	PromptTokens         int `json:"prompt_tokens"`
	CompletionTokens     int `json:"completion_tokens"`
	TotalTokens          int `json:"total_tokens"`
	CacheReadInputTokens int `json:"cache_read_input_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *chatUsage) toUsageMetadata() *UsageMetadata {
	if u == nil {
		return nil
	}
	cached := u.CacheReadInputTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		cached = u.PromptTokensDetails.CachedTokens
	}
	thoughts := 0
	if u.CompletionTokensDetails != nil {
		thoughts = u.CompletionTokensDetails.ReasoningTokens
	}
	return newUsageMetadata(u.PromptTokens, u.CompletionTokens, thoughts, cached, u.TotalTokens)
}

type pendingToolCall struct {
	wireIndex        int
	slot             int
	id               string
	name             string
	arguments        strings.Builder
	thoughtSignature string
}

// NewStreamConverter wraps an OpenAI chat.completion.chunk SSE stream and emits
// the equivalent Gemini :streamGenerateContent?alt=sse stream without ever
// emitting a data: [DONE] sentinel. The returned reader owns body and closes
// it on Close.
func NewStreamConverter(body io.ReadCloser, model string) io.ReadCloser {
	var reader *bufio.Reader
	if body != nil {
		reader = bufio.NewReader(body)
	}
	return &streamConverter{
		reader:          reader,
		body:            body,
		model:           model,
		buffer:          streaming.NewStreamBuffer(1024),
		toolCalls:       make(map[int]*pendingToolCall),
		wireIndexToSlot: make(map[int]int),
	}
}

// streamConverter is a single-reader io.ReadCloser translating OpenAI SSE
// events into Gemini GenerateContentResponse SSE events.
type streamConverter struct {
	reader       *bufio.Reader
	body         io.ReadCloser
	buffer       streaming.StreamBuffer
	model        string
	responseID   string
	modelVersion string

	toolCalls       map[int]*pendingToolCall
	wireIndexToSlot map[int]int
	nextToolSlot    int
	usage           *chatUsage
	finishReason    string
	// thoughtSignature is the latest thought signature of a text turn.
	thoughtSignature string
	// finished reports that the upstream signalled completion: a finish
	// reason or the [DONE] sentinel.
	finished bool

	finalized bool
	closed    bool
	// endErr is what Read returns, in place of io.EOF, once a stream that
	// failed or stopped early has emitted its error event.
	endErr error
}

func (sc *streamConverter) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if sc.buffer.Len() > 0 {
		return sc.buffer.Read(p), nil
	}
	if sc.finalized || sc.closed || sc.reader == nil {
		return 0, sc.endOfStream()
	}

	for {
		line, err := sc.reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && sc.consumeLine(line) {
			sc.finished = true
			sc.end(nil)
		}
		if err != nil {
			sc.end(err)
		}
		if sc.buffer.Len() > 0 {
			return sc.buffer.Read(p), nil
		}
		if sc.finalized {
			return 0, sc.endOfStream()
		}
	}
}

func (sc *streamConverter) endOfStream() error {
	if sc.endErr != nil {
		return sc.endErr
	}
	return io.EOF
}

func (sc *streamConverter) Close() error {
	if sc.closed {
		return nil
	}
	sc.closed = true
	sc.buffer.Release()
	if sc.body == nil {
		return nil
	}
	return sc.body.Close()
}

// consumeLine processes one non-empty SSE line and returns true when [DONE] is
// encountered.
func (sc *streamConverter) consumeLine(line []byte) bool {
	if sc.finalized {
		return false
	}
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if len(payload) == 0 {
		return false
	}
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
	if trimmedErr := bytes.TrimSpace(chunk.Error); len(trimmedErr) > 0 && !core.IsJSONNull(trimmedErr) {
		// An error the upstream reports mid-stream fails the turn, even after
		// a finish reason: it is relayed and the stream ends as incomplete.
		payload := errorResponseFromUpstreamRaw(trimmedErr)
		sc.buffer.AppendBytes(marshalSSEError(payload))
		sc.endErr = streaming.IncompleteStreamError(fmt.Errorf("upstream error: %s", payload.Error.Message))
		sc.finalized = true
		return
	}

	if chunk.ID != "" && sc.responseID == "" {
		sc.responseID = chunk.ID
	}
	if chunk.Model != "" {
		sc.modelVersion = chunk.Model
	} else if sc.modelVersion == "" {
		sc.modelVersion = sc.model
	}

	if chunk.Usage != nil {
		usageCopy := *chunk.Usage
		sc.usage = &usageCopy
	}

	if len(chunk.Choices) == 0 {
		return
	}
	choice := chunk.Choices[0]

	var parts []Part
	reasoning := choice.Delta.ReasoningContent
	if reasoning == "" {
		reasoning = choice.Delta.Reasoning
	}
	if reasoning != "" {
		parts = append(parts, Part{
			Text:    reasoning,
			Thought: true,
		})
	}
	if sig := extractThoughtSignatureFromRaw(choice.Delta.ExtraContent); sig != "" {
		sc.thoughtSignature = sig
	}
	if choice.Delta.Content != "" {
		parts = append(parts, Part{
			Text: choice.Delta.Content,
		})
	}

	for _, tc := range choice.Delta.ToolCalls {
		sc.accumulateToolCall(tc)
	}

	if choice.FinishReason != "" {
		sc.finishReason = mapFinishReason(choice.FinishReason)
		sc.finished = true
	}

	if len(parts) > 0 {
		sc.emitResponse(&GenerateContentResponse{
			Candidates: []Candidate{{
				Content: Content{
					Role:  "model",
					Parts: parts,
				},
				Index: choice.Index,
			}},
			ModelVersion: sc.effectiveModelVersion(),
			ResponseID:   sc.responseID,
		})
	}
}

func (sc *streamConverter) accumulateToolCall(tc chatToolCallDelta) {
	slot, exists := sc.wireIndexToSlot[tc.Index]
	if !exists || (tc.ID != "" && sc.toolCalls[slot].id != "" && tc.ID != sc.toolCalls[slot].id) {
		slot = sc.nextToolSlot
		sc.nextToolSlot++
		sc.wireIndexToSlot[tc.Index] = slot
		sc.toolCalls[slot] = &pendingToolCall{
			wireIndex: tc.Index,
			slot:      slot,
		}
	}
	pending := sc.toolCalls[slot]
	if tc.ID != "" && pending.id == "" {
		pending.id = tc.ID
	}
	if tc.Function.Name != "" && pending.name == "" {
		pending.name = tc.Function.Name
	}
	if tc.Function.Arguments != "" {
		pending.arguments.WriteString(tc.Function.Arguments)
	}
	if sig := extractThoughtSignatureFromRaw(tc.ExtraContent); sig != "" && pending.thoughtSignature == "" {
		pending.thoughtSignature = sig
	}
}

// end closes the converted stream once the upstream stops. An upstream that
// signalled completion (a finish reason or [DONE]) ends with the final event:
// the function calls, the finish reason and the usage. One that stopped early
// ends with an error event instead, and Read then fails with
// streaming.ErrStreamIncomplete, so a truncated answer is neither presented to
// the client as a finished turn nor recorded as one. The message stays
// generic: the underlying read error can name upstream hosts.
func (sc *streamConverter) end(err error) {
	if sc.finalized {
		return
	}
	sc.finalized = true
	if !sc.finished {
		sc.endErr = streaming.IncompleteStreamError(err)
		sc.buffer.AppendBytes(marshalSSEError(newErrorResponse(
			http.StatusBadGateway, streaming.ErrStreamIncomplete.Error(), "UNAVAILABLE",
		)))
		return
	}

	parts := sc.flushToolCallParts()
	if len(parts) == 0 && sc.thoughtSignature != "" {
		// A text turn's signature rides on a closing empty text part.
		parts = append(parts, Part{ThoughtSignature: sc.thoughtSignature})
	}
	finishReason := sc.finishReason
	if finishReason == "" {
		finishReason = "STOP"
	}
	sc.emitResponse(&GenerateContentResponse{
		Candidates: []Candidate{{
			Content: Content{
				Role:  "model",
				Parts: parts,
			},
			FinishReason: finishReason,
		}},
		UsageMetadata: sc.usage.toUsageMetadata(),
		ModelVersion:  sc.effectiveModelVersion(),
		ResponseID:    sc.responseID,
	})
}

func (sc *streamConverter) flushToolCallParts() []Part {
	if len(sc.toolCalls) == 0 {
		return []Part{}
	}
	ordered := make([]*pendingToolCall, 0, len(sc.toolCalls))
	for _, tc := range sc.toolCalls {
		ordered = append(ordered, tc)
	}
	slices.SortFunc(ordered, func(a, b *pendingToolCall) int {
		if a.wireIndex != b.wireIndex {
			return a.wireIndex - b.wireIndex
		}
		return a.slot - b.slot
	})

	parts := make([]Part, 0, len(ordered))
	for _, tc := range ordered {
		parts = append(parts, Part{
			FunctionCall: &FunctionCall{
				ID:   tc.id,
				Name: tc.name,
				Args: parseToolArgs(tc.arguments.String()),
			},
			ThoughtSignature: tc.thoughtSignature,
		})
	}
	return parts
}

func (sc *streamConverter) effectiveModelVersion() string {
	if sc.modelVersion != "" {
		return sc.modelVersion
	}
	return sc.model
}

func (sc *streamConverter) emitResponse(resp *GenerateContentResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		return
	}
	sc.buffer.AppendString("data: ")
	sc.buffer.AppendBytes(data)
	sc.buffer.AppendString("\n\n")
}

func extractThoughtSignatureFromRaw(raw json.RawMessage) string {
	vendor := core.KeepExtraContentVendor(raw, core.ExtraContentVendorGoogle)
	if len(vendor) == 0 {
		return ""
	}
	var extra struct {
		Google struct {
			ThoughtSignature string `json:"thought_signature"`
		} `json:"google"`
	}
	if err := json.Unmarshal(vendor, &extra); err != nil {
		return ""
	}
	return extra.Google.ThoughtSignature
}
