package providers

import (
	"bytes"
	"cmp"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

// OpenAIResponsesStreamConverter wraps an OpenAI-compatible SSE stream
// and converts it to Responses API format.
// Used by providers that have OpenAI-compatible streaming (Groq, Gemini, etc.)
type OpenAIResponsesStreamConverter struct {
	reader               io.ReadCloser
	model                string
	provider             string
	responseID           string
	createdAt            int64
	output               *ResponsesOutputEventState
	toolCalls            map[int]*ResponsesOutputToolCallState
	assistantOutputIndex int
	nextOutputIndex      int
	imageAfterMessage    bool // an image followed the message item; later text opens a new one
	extraAwaitsMessage   bool // replay state that followed an image waits for the next message item
	buffer               streaming.StreamBuffer
	lineBuffer           streaming.StreamBuffer
	lineScanned          int // leading unread bytes of lineBuffer known to hold no newline
	readBuf              []byte
	closed               bool
	sentCreate           bool
	sentDone             bool
	sawFinish            bool            // upstream signalled completion (finish_reason or [DONE])
	finishReason         string          // first finish_reason seen, used for incomplete_details
	pendingErr           error           // upstream read error deferred until terminal events are drained
	cachedUsage          json.RawMessage // Stores usage from final chunk for inclusion in response.completed
}

// NewOpenAIResponsesStreamConverter creates a new converter that transforms
// OpenAI-format SSE streams to Responses API format.
func NewOpenAIResponsesStreamConverter(reader io.ReadCloser, model, provider string, toolNames ...*ResponsesToolNameMap) *OpenAIResponsesStreamConverter {
	responseID := "resp_" + uuid.New().String()
	return &OpenAIResponsesStreamConverter{
		reader:     reader,
		model:      model,
		provider:   provider,
		responseID: responseID,
		createdAt:  time.Now().Unix(),
		output:     NewResponsesOutputEventState(responseID, toolNames...),
		toolCalls:  make(map[int]*ResponsesOutputToolCallState),
		buffer:     streaming.NewStreamBuffer(4096),
		lineBuffer: streaming.NewStreamBuffer(1024),
		readBuf:    make([]byte, 1024),
	}
}

// openAIStreamChunk is the subset of an OpenAI chat.completion.chunk the
// converter consumes. Typed decoding avoids a map[string]any per chunk.
type openAIStreamChunk struct {
	Error   json.RawMessage `json:"error"`
	Usage   json.RawMessage `json:"usage"`
	Choices []struct {
		Delta struct {
			Content          string                `json:"content"`
			ReasoningContent string                `json:"reasoning_content"`
			Reasoning        string                `json:"reasoning"`
			ToolCalls        []openAIChunkToolCall `json:"tool_calls"`
			ExtraContent     json.RawMessage       `json:"extra_content"`
			Images           json.RawMessage       `json:"images"`
			// ContentChunks is the MistralContentChunksField member.
			ContentChunks []json.RawMessage `json:"mistral_content_chunks"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// responsesStreamUsage is the conservative Responses API representation of a
// Chat Completions usage object. Keeping this local avoids the generic unknown-
// field preservation path on every streamed response.
type responsesStreamUsage struct {
	InputTokens         int                           `json:"input_tokens"`
	OutputTokens        int                           `json:"output_tokens"`
	TotalTokens         int                           `json:"total_tokens"`
	InputTokensDetails  *core.PromptTokensDetails     `json:"input_tokens_details,omitempty"`
	OutputTokensDetails *core.CompletionTokensDetails `json:"output_tokens_details,omitempty"`
}

type openAIChunkToolCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content"`
}

func (sc *OpenAIResponsesStreamConverter) ensureToolCallState(index int) *ResponsesOutputToolCallState {
	state := sc.toolCalls[index]
	if state == nil {
		state = &ResponsesOutputToolCallState{OutputIndex: -1}
		sc.toolCalls[index] = state
	}
	return state
}

// reasoningOutputIndex is always 0: reasoning content precedes any visible
// text or tool call in a reasoning model's stream, so the reasoning item (if
// any) always claims the first output slot.
const reasoningOutputIndex = 0

func (sc *OpenAIResponsesStreamConverter) reserveReasoningOutput() {
	if sc.output.ReasoningReserved() {
		return
	}
	sc.output.ReserveReasoning()
	sc.nextOutputIndex++
}

func (sc *OpenAIResponsesStreamConverter) outputAlreadyStarted() bool {
	if sc.output.AssistantStarted() || sc.output.HasClosedItems() {
		return true
	}
	for _, state := range sc.toolCalls {
		if state != nil && state.Started {
			return true
		}
	}
	return false
}

func (sc *OpenAIResponsesStreamConverter) reserveAssistantOutput() {
	if sc.output.AssistantReserved() {
		return
	}

	sc.assistantOutputIndex = sc.nextOutputIndex
	sc.nextOutputIndex++
	sc.output.ReserveAssistant()
}

func (sc *OpenAIResponsesStreamConverter) startToolCall(state *ResponsesOutputToolCallState) string {
	if state == nil || state.Started || strings.TrimSpace(state.CallID) == "" || strings.TrimSpace(state.Name) == "" {
		return ""
	}
	if state.OutputIndex < 0 {
		state.OutputIndex = sc.nextOutputIndex
		sc.nextOutputIndex++
	}
	return sc.output.StartToolCall(state, false)
}

func (sc *OpenAIResponsesStreamConverter) forceStartToolCall(state *ResponsesOutputToolCallState) string {
	if state.Started {
		return ""
	}
	if strings.TrimSpace(state.Name) == "" {
		state.Name = "unknown"
	}
	return sc.startToolCall(state)
}

func (sc *OpenAIResponsesStreamConverter) completePendingToolCalls() string {
	return sc.finishPendingToolCalls("completed")
}

func (sc *OpenAIResponsesStreamConverter) finishPendingToolCalls(status string) string {
	indices := make([]int, 0, len(sc.toolCalls))
	for index := range sc.toolCalls {
		indices = append(indices, index)
	}
	slices.Sort(indices)

	var out bytes.Buffer
	for _, index := range indices {
		state := sc.toolCalls[index]
		if state == nil || state.Completed {
			continue
		}
		out.WriteString(sc.forceStartToolCall(state))
		if !state.Started {
			continue
		}
		out.WriteString(sc.output.FinishToolCall(state, status, false))
	}

	return out.String()
}

// argumentsDelta renders an argument delta event for a started call.
func (sc *OpenAIResponsesStreamConverter) argumentsDelta(state *ResponsesOutputToolCallState, delta string) string {
	if delta == "" {
		return ""
	}
	return sc.output.WriteEvent("response.function_call_arguments.delta", map[string]any{
		"type":         "response.function_call_arguments.delta",
		"item_id":      state.ItemID,
		"output_index": state.OutputIndex,
		"delta":        delta,
	})
}

func (sc *OpenAIResponsesStreamConverter) handleToolCallDeltas(toolCalls []openAIChunkToolCall) string {
	var out bytes.Buffer

	out.WriteString(sc.closeReasoningAndMessage())

	for _, toolCall := range toolCalls {
		if toolCall.Index == nil {
			continue
		}

		state := sc.ensureToolCallState(*toolCall.Index)
		// Some upstreams number every parallel call with the same index. A
		// name with a different id is a new call: close the old one and set it
		// aside for the terminal output, out of reach of upstream indexes.
		if !state.Completed && toolCall.Function.Name != "" &&
			strings.TrimSpace(toolCall.ID) != "" && strings.TrimSpace(state.CallID) != "" &&
			strings.TrimSpace(toolCall.ID) != strings.TrimSpace(state.CallID) {
			// A call that only starts now still owes the delta for its
			// buffered arguments, which stream transforms work on.
			if added := sc.forceStartToolCall(state); added != "" {
				out.WriteString(added)
				out.WriteString(sc.argumentsDelta(state, state.Arguments.String()))
			}
			out.WriteString(sc.output.CompleteToolCall(state, false))
			sc.output.SetAsideToolCall(state)
			delete(sc.toolCalls, *toolCall.Index)
			state = sc.ensureToolCallState(*toolCall.Index)
		}
		// A delta for an already-closed call (stray chunk after its
		// output_item.done) must not mutate the arguments that event declared.
		if state.Completed {
			continue
		}
		if id := strings.TrimSpace(toolCall.ID); id != "" {
			state.CallID = id
		}
		if toolCall.Function.Name != "" {
			state.Name = toolCall.Function.Name
		}
		// A later delta's explicit null must not erase a signature already seen.
		if extra := bytes.TrimSpace(toolCall.ExtraContent); len(extra) > 0 && !bytes.Equal(extra, []byte("null")) {
			state.ExtraContent = extra
		}

		arguments := toolCall.Function.Arguments
		hadStarted := state.Started
		if arguments != "" {
			_, _ = state.Arguments.WriteString(arguments)
		}
		out.WriteString(sc.startToolCall(state))

		if state.Started {
			delta := ""
			if !hadStarted && state.Arguments.Len() > 0 {
				delta = state.Arguments.String()
			} else if arguments != "" {
				delta = arguments
			}
			out.WriteString(sc.argumentsDelta(state, delta))
		}
	}

	return out.String()
}

// processChunk translates one chat.completion.chunk payload into Responses
// API events appended to the output buffer.
func (sc *OpenAIResponsesStreamConverter) processChunk(data []byte) {
	// The terminal event already declared the full output; a stray chunk
	// after it must not emit events the response does not contain.
	if sc.sentDone {
		return
	}
	var chunk openAIStreamChunk
	if err := json.Unmarshal(data, &chunk); err != nil {
		// One off-spec member type aborts the whole typed decode; re-parse
		// tolerantly so the chunk's remaining deltas and usage still flow
		// (Postel's law), paying the generic-map cost only for such chunks.
		sc.processChunkTolerant(data)
		return
	}
	if len(bytes.TrimSpace(chunk.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(chunk.Error), []byte("null")) {
		sc.appendFailedEvents(chunk.Error)
		return
	}

	// Capture usage if present and object-shaped (OpenAI sends it in the
	// final chunk); anything else must not leak into response.completed.
	if usage := bytes.TrimSpace(chunk.Usage); len(usage) > 0 && usage[0] == '{' {
		sc.cachedUsage = usage
	}

	if len(chunk.Choices) == 0 {
		return
	}
	choice := &chunk.Choices[0]

	// Any finish_reason means the model finished generating; some providers
	// close the stream without a trailing [DONE] marker (Postel's law).
	if choice.FinishReason != "" {
		sc.recordFinishReason(choice.FinishReason)
	}

	// Recorded before the text and tool calls of the same delta: a tool call
	// closes the message item on the spot, and its output_item.done must
	// already carry the state. Text after an image opens its new item first,
	// so the state lands on the item it arrived with; so do chunks that
	// follow a closed message, which is why they come before the replay
	// state of the same delta.
	sc.openMessageAfterImage(choice.Delta.Content != "", choice.Delta.ExtraContent)
	sc.appendContentChunks(choice.Delta.ContentChunks)
	sc.setMessageExtraContent(choice.Delta.ExtraContent)
	// "reasoning_content" wins over the vendor "reasoning" member (Groq,
	// OpenRouter), the same precedence the streaming codec applies.
	if reasoning := cmp.Or(choice.Delta.ReasoningContent, choice.Delta.Reasoning); reasoning != "" {
		sc.appendReasoningDelta(reasoning)
	}
	if choice.Delta.Content != "" {
		sc.appendTextDelta(choice.Delta.Content)
	}
	sc.appendImages(choice.Delta.Images)
	if len(choice.Delta.ToolCalls) > 0 {
		sc.buffer.AppendString(sc.handleToolCallDeltas(choice.Delta.ToolCalls))
	}
	if choice.FinishReason == "tool_calls" {
		sc.buffer.AppendString(sc.completePendingToolCalls())
	}
}

// setMessageExtraContent records turn-wide replay state carried on the
// message delta (a Gemini 3 text-turn thought signature). It arrives on the
// last delta, after the reasoning slot is gone, so it rides on the assistant
// message item, which the Responses input side already replays. Callers
// record it before the rest of the delta so an item closed by that same delta
// carries it. A null delta leaves the value alone.
func (sc *OpenAIResponsesStreamConverter) setMessageExtraContent(raw json.RawMessage) {
	extra := bytes.TrimSpace(raw)
	if len(extra) == 0 || bytes.Equal(extra, []byte("null")) {
		return
	}
	if sc.reasoningOwnsExtraContent(extra) {
		sc.reserveReasoningOutput()
		sc.output.SetReasoningExtraContent(extra)
		return
	}
	sc.output.SetAssistantExtraContent(extra)
}

// reasoningOwnsExtraContent reports whether message-level replay state
// belongs on the reasoning item instead of the message item. Thinking blocks
// (extra_content.anthropic.thinking_blocks, which the bedrock adapter streams
// as each block closes) describe the turn's reasoning, and a turn that goes
// straight to a tool call has no message item to carry them, so they ride on
// the reasoning item, where the buffered translation puts them too. A turn
// whose thinking is all redacted has no reasoning text, so the state itself
// opens the item, unless a later item has already taken its place. Any other
// state, such as a Gemini text-turn signature, stays on the message.
func (sc *OpenAIResponsesStreamConverter) reasoningOwnsExtraContent(extra json.RawMessage) bool {
	fields := core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{core.ExtraContentField: extra})
	var vendor map[string]json.RawMessage
	if json.Unmarshal(fields.ExtraContent(core.ExtraContentVendorAnthropic), &vendor) != nil || len(vendor[core.ThinkingBlocksField]) == 0 {
		return false
	}
	return sc.output.ReasoningReserved() || !sc.outputAlreadyStarted()
}

// appendContentChunks records the content chunks of a delta
// (MistralContentChunksField) for the message item. Callers record them
// before the rest of the delta, so a tool call in the same delta closes the
// item with them, and before the delta's replay state, so that state follows
// them to a new item. Chunks that arrive after the item closed go to a new
// message item, opened at the end of the stream at the latest, instead of
// changing one whose output_item.done is already out.
func (sc *OpenAIResponsesStreamConverter) appendContentChunks(chunks []json.RawMessage) {
	if len(chunks) == 0 {
		return
	}
	if sc.output.AssistantDone() {
		sc.output.StartNextAssistantMessage(sc.assistantOutputIndex)
	}
	sc.output.AppendAssistantContentChunks(chunks)
}

// processChunkTolerant mirrors processChunk with per-field type assertions, so
// a single off-spec member only skips itself instead of the whole chunk.
func (sc *OpenAIResponsesStreamConverter) processChunkTolerant(data []byte) {
	if sc.sentDone {
		return
	}
	var chunk map[string]any
	if err := json.Unmarshal(data, &chunk); err != nil {
		return
	}
	if streamErr, present := chunk["error"]; present && streamErr != nil {
		raw, err := json.Marshal(streamErr)
		if err == nil {
			sc.appendFailedEvents(raw)
		}
		return
	}

	if usage, ok := chunk["usage"].(map[string]any); ok {
		if raw, err := json.Marshal(usage); err == nil {
			sc.cachedUsage = raw
		}
	}

	choices, ok := chunk["choices"].([]any)
	if !ok || len(choices) == 0 {
		return
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return
	}
	if delta, ok := choice["delta"].(map[string]any); ok {
		content, _ := delta["content"].(string)
		var extra json.RawMessage
		if value, ok := delta["extra_content"]; ok && value != nil {
			extra, _ = json.Marshal(value)
		}
		sc.openMessageAfterImage(content != "", extra)
		if _, ok := delta[MistralContentChunksField]; ok {
			sc.appendContentChunks(rawDeltaContentChunks(data))
		}
		sc.setMessageExtraContent(extra)
		reasoning, _ := delta["reasoning_content"].(string)
		if reasoning == "" {
			reasoning, _ = delta["reasoning"].(string)
		}
		if reasoning != "" {
			sc.appendReasoningDelta(reasoning)
		}
		if content != "" {
			sc.appendTextDelta(content)
		}
		if images, ok := delta[core.ChatImagesField].([]any); ok && len(images) > 0 {
			if raw, err := json.Marshal(images); err == nil {
				sc.appendImages(raw)
			}
		}
		if toolCalls, ok := delta["tool_calls"].([]any); ok && len(toolCalls) > 0 {
			sc.buffer.AppendString(sc.handleToolCallDeltas(chunkToolCallsFromAny(toolCalls)))
		}
	}
	finishReason, _ := choice["finish_reason"].(string)
	if finishReason != "" {
		sc.recordFinishReason(finishReason)
	}
	if finishReason == "tool_calls" {
		sc.buffer.AppendString(sc.completePendingToolCalls())
	}
}

// rawDeltaContentChunks decodes only the MistralContentChunksField member of
// a chunk's first delta. The tolerant path uses it instead of the generic
// map, which would round a reference id above 2^53 to a float.
func rawDeltaContentChunks(data []byte) []json.RawMessage {
	var chunk struct {
		Choices []struct {
			Delta struct {
				ContentChunks []json.RawMessage `json:"mistral_content_chunks"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &chunk); err != nil || len(chunk.Choices) == 0 {
		return nil
	}
	return chunk.Choices[0].Delta.ContentChunks
}

// chunkToolCallsFromAny converts generically parsed tool-call deltas into the
// typed form, dropping entries without a usable numeric index.
func chunkToolCallsFromAny(items []any) []openAIChunkToolCall {
	calls := make([]openAIChunkToolCall, 0, len(items))
	for _, item := range items {
		toolCall, ok := item.(map[string]any)
		if !ok {
			continue
		}
		index, ok := normalizeToolCallIndex(toolCall["index"])
		if !ok {
			continue
		}
		call := openAIChunkToolCall{Index: &index}
		call.ID, _ = toolCall["id"].(string)
		if function, ok := toolCall["function"].(map[string]any); ok {
			call.Function.Name, _ = function["name"].(string)
			call.Function.Arguments, _ = function["arguments"].(string)
		}
		if extra, ok := toolCall["extra_content"]; ok && extra != nil {
			call.ExtraContent, _ = json.Marshal(extra)
		}
		calls = append(calls, call)
	}
	return calls
}

func normalizeToolCallIndex(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case float64:
		return int(v), true
	default:
		return 0, false
	}
}

// appendReasoningDelta records raw provider reasoning and starts the reasoning
// item before emitting its reasoning_text delta.
func (sc *OpenAIResponsesStreamConverter) appendReasoningDelta(content string) {
	// Output indexes cannot be rewritten after an item has been emitted. Some
	// OpenAI-compatible providers send a stray late reasoning delta; dropping
	// that extension is safer than producing two items at index 0 or reopening
	// an item after response.output_item.done.
	if sc.output.ReasoningDone() || (!sc.output.ReasoningReserved() && sc.outputAlreadyStarted()) {
		return
	}
	sc.reserveReasoningOutput()
	sc.buffer.AppendString(sc.output.AppendReasoningDelta(reasoningOutputIndex, content))
}

// appendTextDelta records assistant text and emits its output_text.delta event.
func (sc *OpenAIResponsesStreamConverter) appendTextDelta(content string) {
	sc.buffer.AppendString(sc.output.CompleteReasoningOutput(reasoningOutputIndex))
	sc.reserveAssistantOutput()
	sc.buffer.AppendString(sc.output.AppendAssistantDelta(sc.assistantOutputIndex, content))
}

// openMessageAfterImage sets aside the message item an image followed, so the
// text or replay state that follows goes in a new message item after the
// image instead of changing one whose output_item.done is already out. Replay
// state without text (Gemini's trailing empty part carrying a signature)
// still gets its message item at the end of the stream. Text after a tool
// call alone keeps its existing handling.
func (sc *OpenAIResponsesStreamConverter) openMessageAfterImage(hasText bool, extra json.RawMessage) {
	hasExtra := !core.IsJSONNull(bytes.TrimSpace(extra))
	if !sc.imageAfterMessage || (!hasText && !hasExtra) {
		return
	}
	sc.imageAfterMessage = false
	sc.output.StartNextAssistantMessage(sc.assistantOutputIndex)
	sc.extraAwaitsMessage = !hasText
}

// closeReasoningAndMessage finishes the reasoning and message items before a
// new item opens, so item lifecycles never overlap.
func (sc *OpenAIResponsesStreamConverter) closeReasoningAndMessage() string {
	out := sc.output.CompleteReasoningOutput(reasoningOutputIndex)
	if sc.output.AssistantStarted() && !sc.output.AssistantDone() {
		out += sc.output.CompleteAssistantOutput(sc.assistantOutputIndex)
	}
	return out
}

// appendImages emits the generated images of a delta (the OpenRouter-style
// "images" member) as image_generation_call items, the shape non-streaming
// Responses use. Images without a base64 data URL and malformed entries are
// skipped, and a malformed member is ignored rather than failing the stream.
func (sc *OpenAIResponsesStreamConverter) appendImages(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	images := core.ChatImageParts(raw)
	for _, image := range images {
		fields, ok := imageGenerationCallFields(image)
		if !ok {
			continue
		}
		sc.buffer.AppendString(sc.closeReasoningAndMessage())
		if sc.output.AssistantStarted() {
			sc.imageAfterMessage = true
		}
		index := sc.nextOutputIndex
		sc.nextOutputIndex++
		sc.buffer.AppendString(sc.output.AppendImageGenerationCall(index, fields))
	}
}

// recordFinishReason marks the upstream turn finished and keeps the first
// finish reason, which decides whether the response completed or stopped
// early.
func (sc *OpenAIResponsesStreamConverter) recordFinishReason(reason string) {
	sc.sawFinish = true
	if sc.finishReason == "" {
		sc.finishReason = reason
	}
}

// appendTerminalEvents flushes open output items and appends the terminal
// event plus the trailing [DONE] marker exactly once. Streams the upstream
// finished (a finish_reason or [DONE] was seen) end with response.completed,
// unless the finish reason says the turn stopped early (max_output_tokens,
// content_filter); interrupted streams end with response.incomplete and close
// their open items with status "incomplete" instead of fabricating completion.
func (sc *OpenAIResponsesStreamConverter) appendTerminalEvents() {
	if sc.sentDone {
		return
	}
	sc.sentDone = true
	status := "completed"
	eventName := "response.completed"
	incompleteReason := "interrupted"
	if sc.sawFinish {
		incompleteReason = ResponsesIncompleteReason(sc.finishReason)
	}
	if incompleteReason != "" {
		status = "incomplete"
		eventName = "response.incomplete"
	}
	sc.buffer.AppendString(sc.output.FinishReasoningOutput(reasoningOutputIndex, status))
	// Content chunks that arrived without any text still need a message item
	// to ride on. It is reserved here, not on arrival, so it cannot take the
	// reasoning item's slot.
	if sc.extraAwaitsMessage || sc.output.HasAssistantContentChunks() {
		sc.reserveAssistantOutput()
	}
	sc.buffer.AppendString(sc.output.FinishAssistantOutput(sc.assistantOutputIndex, status))
	sc.buffer.AppendString(sc.finishPendingToolCalls(status))
	responseData := map[string]any{
		"id":         sc.responseID,
		"object":     "response",
		"status":     status,
		"model":      sc.model,
		"provider":   sc.provider,
		"created_at": sc.createdAt,
		"output":     sc.output.FinalOutputItems(reasoningOutputIndex, sc.assistantOutputIndex, sc.toolCalls, false),
	}
	if incompleteReason != "" {
		responseData["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	// Include usage data if captured from OpenAI stream, renamed from Chat
	// Completions field names (prompt_tokens/completion_tokens) to the
	// Responses API's (input_tokens/output_tokens) — clients like Codex
	// require the latter and fail to parse response.completed without them.
	if sc.cachedUsage != nil {
		if usage, ok := chatUsageToResponsesUsage(sc.cachedUsage); ok {
			responseData["usage"] = usage
		}
	}
	sc.buffer.AppendString(sc.output.FinishResponse(eventName, responseData))
}

func (sc *OpenAIResponsesStreamConverter) appendFailedEvents(raw json.RawMessage) {
	if sc.sentDone {
		return
	}
	sc.sentDone = true

	var upstream struct {
		Type    string          `json:"type"`
		Message string          `json:"message"`
		Code    json.RawMessage `json:"code"`
	}
	if err := json.Unmarshal(raw, &upstream); err != nil {
		_ = json.Unmarshal(raw, &upstream.Message)
	}
	var code string
	_ = json.Unmarshal(upstream.Code, &code)
	if code == "" {
		code = upstream.Type
	}
	if code == "" {
		code = "provider_error"
	}
	if strings.TrimSpace(upstream.Message) == "" {
		upstream.Message = "provider stream failed"
	}

	responseData := map[string]any{
		"id":         sc.responseID,
		"object":     "response",
		"status":     "failed",
		"model":      sc.model,
		"provider":   sc.provider,
		"created_at": sc.createdAt,
		"output":     []map[string]any{},
		"error": map[string]any{
			"code":    code,
			"message": upstream.Message,
		},
	}
	sc.buffer.AppendString(sc.output.FinishResponse("response.failed", responseData))
}

// chatUsageToResponsesUsage renames a valid Chat Completions usage object into
// the conservative Responses API shape. Malformed usage is omitted rather than
// making clients reject an otherwise successful response.completed event.
func chatUsageToResponsesUsage(raw json.RawMessage) (responsesStreamUsage, bool) {
	var chatUsage struct {
		PromptTokens            int                           `json:"prompt_tokens"`
		CompletionTokens        int                           `json:"completion_tokens"`
		TotalTokens             int                           `json:"total_tokens"`
		PromptTokensDetails     *core.PromptTokensDetails     `json:"prompt_tokens_details"`
		CompletionTokensDetails *core.CompletionTokensDetails `json:"completion_tokens_details"`
	}
	chatUsage.PromptTokens = -1
	chatUsage.CompletionTokens = -1
	chatUsage.TotalTokens = -1
	if err := json.Unmarshal(raw, &chatUsage); err != nil {
		return responsesStreamUsage{}, false
	}
	if chatUsage.PromptTokens < 0 || chatUsage.CompletionTokens < 0 || chatUsage.TotalTokens < 0 {
		return responsesStreamUsage{}, false
	}
	return responsesStreamUsage{
		InputTokens:         chatUsage.PromptTokens,
		OutputTokens:        chatUsage.CompletionTokens,
		TotalTokens:         chatUsage.TotalTokens,
		InputTokensDetails:  chatUsage.PromptTokensDetails,
		OutputTokensDetails: chatUsage.CompletionTokensDetails,
	}, true
}

func (sc *OpenAIResponsesStreamConverter) Read(p []byte) (n int, err error) {
	if sc.closed {
		return 0, io.EOF
	}

	// If we have buffered data, return it first
	if sc.buffer.Len() > 0 {
		return sc.buffer.Read(p), nil
	}

	// Terminal events for a failed upstream read have been drained; surface
	// the deferred error now.
	if sc.pendingErr != nil {
		pendingErr := sc.pendingErr
		sc.closed = true
		sc.releaseBuffers()
		_ = sc.reader.Close()
		if pendingErr == io.EOF {
			return 0, io.EOF
		}
		return 0, pendingErr
	}

	// Open the stream with response.created and response.in_progress first
	if !sc.sentCreate {
		sc.sentCreate = true
		sc.buffer.AppendString(sc.output.StartResponse(map[string]any{
			"id":         sc.responseID,
			"object":     "response",
			"status":     "in_progress",
			"model":      sc.model,
			"provider":   sc.provider,
			"created_at": sc.createdAt,
		}))
		return sc.buffer.Read(p), nil
	}

	// Read from the underlying stream until there is output. A large line
	// (a multi-MB image) spans many reads; returning an empty read for each
	// would make readers such as bufio fail with io.ErrNoProgress.
	for {
		nr, readErr := sc.reader.Read(sc.readBuf)
		if nr > 0 {
			sc.lineBuffer.AppendBytes(sc.readBuf[:nr])

			// Process complete lines. A partial line is not rescanned on every
			// read: a multi-MB image line arrives in many small reads, and
			// searching it from the start each time is quadratic.
			for {
				unread := sc.lineBuffer.Unread()
				idx := bytes.IndexByte(unread[sc.lineScanned:], '\n')
				if idx == -1 {
					sc.lineScanned = len(unread)
					break
				}
				idx += sc.lineScanned
				sc.lineScanned = 0

				line := unread[:idx]
				sc.lineBuffer.Consume(idx + 1)

				line = bytes.TrimSpace(line)
				if len(line) == 0 {
					continue
				}

				// SSE allows the field name with or without a space before
				// the value; both spellings carry a chunk.
				if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
					data = bytes.TrimLeft(data, " ")
					if bytes.Equal(data, []byte("[DONE]")) {
						sc.sawFinish = true
						sc.appendTerminalEvents()
						continue
					}
					sc.processChunk(data)
				}
			}
		}

		if readErr != nil {
			// Any upstream read failure — clean EOF, io.ErrUnexpectedEOF from a
			// chunked body cut mid-transfer, a connection reset — ends the
			// upstream stream, so emit the terminal events (response.incomplete
			// unless completion was signalled) before surfacing a non-EOF error.
			sc.appendTerminalEvents()

			if sc.buffer.Len() > 0 {
				sc.pendingErr = readErr
				return sc.buffer.Read(p), nil
			}

			sc.closed = true
			sc.releaseBuffers()
			_ = sc.reader.Close()
			if readErr == io.EOF {
				return 0, io.EOF
			}
			return 0, readErr
		}

		if sc.buffer.Len() > 0 {
			return sc.buffer.Read(p), nil
		}
		if nr == 0 {
			// The upstream read returned nothing; let the caller retry.
			return 0, nil
		}
	}
}

func (sc *OpenAIResponsesStreamConverter) Close() error {
	if sc.closed {
		sc.releaseBuffers()
		return nil
	}
	sc.closed = true
	sc.releaseBuffers()
	return sc.reader.Close()
}

func (sc *OpenAIResponsesStreamConverter) releaseBuffers() {
	sc.buffer.Release()
	sc.lineBuffer.Release()
}
