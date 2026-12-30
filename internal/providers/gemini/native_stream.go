package gemini

import (
	"bufio"
	"bytes"
	"io"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

// maxNativeStreamLineBytes caps one SSE line of a native stream. A generated
// image arrives whole as base64 in a single event: a 4K (16 MP) PNG commonly
// runs 5-15 MB, about 7-20 MB in base64, past the usual 4 MiB. The cap is a
// ceiling, not an allocation; the line buffer grows only as far as the
// largest event. Events are handled as bytes so each one is copied as few
// times as the decode and re-encode need.
const maxNativeStreamLineBytes = 32 << 20

type geminiNativeStream struct {
	reader *io.PipeReader
	body   io.ReadCloser
}

func newGeminiNativeStream(body io.ReadCloser, model string, includeUsage bool, providerName string) io.ReadCloser {
	if providerName == "" {
		providerName = "gemini"
	}
	pr, pw := io.Pipe()
	stream := &geminiNativeStream{reader: pr, body: body}
	go convertGeminiNativeStream(body, pw, model, includeUsage, providerName)
	return stream
}

func (s *geminiNativeStream) Read(p []byte) (int, error) {
	return s.reader.Read(p)
}

func (s *geminiNativeStream) Close() error {
	_ = s.reader.Close()
	return s.body.Close()
}

func convertGeminiNativeStream(body io.ReadCloser, out *io.PipeWriter, model string, includeUsage bool, providerName string) {
	defer func() { _ = body.Close() }()

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxNativeStreamLineBytes)

	state := geminiStreamState{
		model:        model,
		providerName: providerName,
		includeUsage: includeUsage,
		created:      time.Now().Unix(),
	}
	var data bytes.Buffer
	for scanner.Scan() {
		line := bytes.TrimRight(scanner.Bytes(), "\r")
		if len(line) == 0 {
			if err := state.consumeEvent(out, data.Bytes()); err != nil {
				_ = out.CloseWithError(err)
				return
			}
			data.Reset()
			continue
		}
		if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.Write(bytes.TrimSpace(payload))
		}
	}
	if data.Len() > 0 {
		if err := state.consumeEvent(out, data.Bytes()); err != nil {
			_ = out.CloseWithError(err)
			return
		}
	}
	if err := scanner.Err(); err != nil {
		_ = out.CloseWithError(err)
		return
	}
	if err := state.writeStreamEnd(out); err != nil {
		_ = out.CloseWithError(err)
		return
	}
	// A stream that failed in-band ends with its error, not [DONE]: a buffered
	// response plugin rebuilds the stream from its chunks and would take
	// [DONE] for a finished answer.
	if !state.stopped {
		_, _ = io.WriteString(out, "data: [DONE]\n\n")
	}
	_ = out.Close()
}

type geminiStreamState struct {
	model        string
	providerName string
	includeUsage bool
	created      int64
	responseID   string
	choices      map[int]*geminiChoiceStreamState
	// stopped is set once an in-band error has been written; nothing follows
	// it.
	stopped     bool
	latestUsage map[string]any
	// outputTokens is the latest non-zero candidatesTokenCount Gemini
	// reported; events without usage don't reset it.
	outputTokens int
}

type geminiChoiceStreamState struct {
	roleSent      bool
	sawToolCalls  bool
	nextToolIndex int
	toolIDs       toolCallIDs
	finishReason  string
	finishMessage string
	// hasOutput reports whether any part streamed for this choice was output
	// (see geminiPartHasOutput); a role-only chunk doesn't count.
	hasOutput bool
}

// consumeEvent converts one native event. raw is only valid for the call.
func (s *geminiStreamState) consumeEvent(out io.Writer, raw []byte) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "[DONE]" || s.stopped {
		return nil
	}

	var event geminiGenerateContentResponse
	if err := json.Unmarshal(raw, &event); err != nil {
		return nativeProviderError(s.providerName, "failed to parse native Gemini stream event", err)
	}
	if s.responseID == "" {
		s.responseID = event.ResponseID
		if s.responseID == "" {
			s.responseID = "chatcmpl-gemini-" + strconv.FormatInt(s.created, 10)
		}
	}

	if err := geminiBlockedPromptError(&event, s.providerName); err != nil {
		s.stopped = true
		return writeOpenAIStreamError(out, err)
	}
	for i, candidate := range event.Candidates {
		if err := s.writeCandidate(out, candidate, i); err != nil {
			return err
		}
	}

	if s.includeUsage {
		// An event without usage keeps the usage an earlier event reported.
		if usage := geminiUsageMap(event.UsageMetadata); usage != nil {
			s.latestUsage = usage
		}
	}
	if event.UsageMetadata.CandidatesTokenCount > 0 {
		s.outputTokens = event.UsageMetadata.CandidatesTokenCount
	}
	return nil
}

// writeCandidate streams one candidate of an event in part order. Generated
// images go in chunks of their own, so stream tools that split or rewrite
// text and tool-call deltas pass them through as is, and the text and tool
// calls between them go in chunks of their own too, so an image keeps its
// place in the turn. The first chunk carries the role and the finish reason
// is recorded even for an image-only candidate.
func (s *geminiStreamState) writeCandidate(out io.Writer, candidate geminiCandidate, fallbackIndex int) error {
	parts := candidate.Content.Parts
	if slices.ContainsFunc(parts, geminiPartHasOutput) {
		s.choiceState(streamChoiceIndex(candidate, fallbackIndex)).hasOutput = true
	}
	supplied := suppliedToolCallIDs(parts)
	start := 0
	// flush writes the parts before end that no image chunk took. An empty
	// run is skipped, except the first: it still sends the role and records
	// the finish reason.
	flush := func(end int) error {
		if start == end && start > 0 {
			return nil
		}
		run := candidate
		run.Content.Parts = parts[start:end]
		choice, ok := s.chatChunkChoice(run, fallbackIndex, supplied)
		if !ok {
			return nil
		}
		return s.writeChoiceChunk(out, choice)
	}
	for i := 0; i < len(parts); i++ {
		image, ok := generatedImage(parts[i])
		if !ok {
			continue
		}
		if err := flush(i); err != nil {
			return err
		}
		images := []core.ContentPart{image}
		for i+1 < len(parts) {
			next, ok := generatedImage(parts[i+1])
			if !ok {
				break
			}
			images = append(images, next)
			i++
		}
		choice := map[string]any{
			"index":         streamChoiceIndex(candidate, fallbackIndex),
			"delta":         map[string]any{core.ChatImagesField: images},
			"finish_reason": nil,
		}
		if err := s.writeChoiceChunk(out, choice); err != nil {
			return err
		}
		start = i + 1
	}
	return flush(len(parts))
}

func (s *geminiStreamState) writeChoiceChunk(out io.Writer, choice map[string]any) error {
	return writeOpenAIStreamChunk(out, map[string]any{
		"id":       s.responseID,
		"object":   "chat.completion.chunk",
		"created":  s.created,
		"model":    s.model,
		"provider": s.providerName,
		"choices":  []map[string]any{choice},
	})
}

// writeStreamEnd ends a stream that ran to completion. Gemini may report a
// candidate's finish reason, and the usage, on any event, so only here is it
// known whether the turn left the client anything to use. An unusable turn,
// such as text followed by a malformed tool call, ends with its usage and a
// 502 error instead of finish reasons, so the client retries rather than
// taking the turn as finished, and the tokens Gemini billed are still
// recorded. No candidates, or a candidate that never reported a finish
// reason, means the upstream closed early: the stream ends with its usage and
// an incomplete-stream error.
func (s *geminiStreamState) writeStreamEnd(out io.Writer) error {
	if s.stopped {
		return nil
	}
	incomplete := len(s.choices) == 0
	for _, choice := range s.choices {
		if choice.finishReason == "" {
			incomplete = true
			break
		}
	}
	if incomplete {
		if err := s.writeFinalUsage(out); err != nil {
			return err
		}
		return streaming.IncompleteStreamError(io.EOF)
	}
	if turnErr := unusableTurnError(s.turnEndings(), s.outputTokens, s.providerName); turnErr != nil {
		if err := s.writeFinalUsage(out); err != nil {
			return err
		}
		s.stopped = true
		return writeOpenAIStreamError(out, turnErr)
	}
	if err := s.writeFinishReasons(out); err != nil {
		return err
	}
	return s.writeFinalUsage(out)
}

// turnEndings returns how each streamed choice ended, in index order so the
// reason an error reports doesn't depend on map order.
func (s *geminiStreamState) turnEndings() []turnEnding {
	endings := make([]turnEnding, 0, len(s.choices))
	for _, index := range slices.Sorted(maps.Keys(s.choices)) {
		state := s.choices[index]
		endings = append(endings, turnEnding{
			finishReason:  state.finishReason,
			finishMessage: state.finishMessage,
			hasOutput:     state.hasOutput,
		})
	}
	return endings
}

// writeFinishReasons emits one final chunk per choice. Gemini may report a
// finish reason on several events, and parallel function calls can arrive in
// separate events, so finish_reason is held back until the stream ends.
func (s *geminiStreamState) writeFinishReasons(out io.Writer) error {
	for _, index := range slices.Sorted(maps.Keys(s.choices)) {
		state := s.choices[index]
		finish := finishReasonFromGemini(state.finishReason, state.sawToolCalls)
		if finish == "" {
			continue
		}
		choice := map[string]any{
			"index":         index,
			"delta":         map[string]any{},
			"finish_reason": finish,
		}
		if err := s.writeChoiceChunk(out, choice); err != nil {
			return err
		}
	}
	return nil
}

func (s *geminiStreamState) writeFinalUsage(out io.Writer) error {
	if !s.includeUsage || s.latestUsage == nil {
		return nil
	}
	chunk := map[string]any{
		"id":       s.responseID,
		"object":   "chat.completion.chunk",
		"created":  s.created,
		"model":    s.model,
		"provider": s.providerName,
		"choices":  []map[string]any{},
		"usage":    s.latestUsage,
	}
	return writeOpenAIStreamChunk(out, chunk)
}

// chatChunkChoice renders the text and tool calls of candidate's parts.
// supplied holds the tool call IDs of the whole candidate, which may be wider
// than these parts.
func (s *geminiStreamState) chatChunkChoice(candidate geminiCandidate, fallbackIndex int, supplied map[string]struct{}) (map[string]any, bool) {
	index := streamChoiceIndex(candidate, fallbackIndex)
	state := s.choiceState(index)

	delta := make(map[string]any)
	if !state.roleSent {
		delta["role"] = "assistant"
		state.roleSent = true
	}

	content, toolCalls, signature := openAIMessageFromGeminiParts(candidate.Content.Parts, &state.toolIDs, supplied)
	if content != "" {
		delta["content"] = content
	}
	if len(toolCalls) > 0 {
		state.sawToolCalls = true
		delta["tool_calls"] = streamToolCalls(toolCalls, state.nextToolIndex)
		state.nextToolIndex += len(toolCalls)
	}
	if signature != "" {
		delta[core.ExtraContentField] = thoughtSignatureExtraFields(signature).Lookup(core.ExtraContentField)
	}

	if finishReasonFromGemini(candidate.FinishReason, false) != "" {
		state.finishReason = candidate.FinishReason
		state.finishMessage = candidate.FinishMessage
	}
	if len(delta) == 0 {
		return nil, false
	}
	return map[string]any{
		"index":         index,
		"delta":         delta,
		"finish_reason": nil,
	}, true
}

func streamChoiceIndex(candidate geminiCandidate, fallbackIndex int) int {
	index := candidate.Index
	if index == 0 && fallbackIndex > 0 {
		index = fallbackIndex
	}
	return index
}

func (s *geminiStreamState) choiceState(index int) *geminiChoiceStreamState {
	if s.choices == nil {
		s.choices = make(map[int]*geminiChoiceStreamState)
	}
	state := s.choices[index]
	if state == nil {
		state = &geminiChoiceStreamState{}
		s.choices[index] = state
	}
	return state
}

func streamToolCalls(toolCalls []core.ToolCall, firstIndex int) []map[string]any {
	out := make([]map[string]any, 0, len(toolCalls))
	for i, call := range toolCalls {
		chunk := map[string]any{
			"index": firstIndex + i,
			"id":    call.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      call.Function.Name,
				"arguments": call.Function.Arguments,
			},
		}
		if extra := call.ExtraFields.Lookup(core.ExtraContentField); len(extra) > 0 {
			chunk[core.ExtraContentField] = extra
		}
		out = append(out, chunk)
	}
	return out
}

func geminiUsageMap(usage geminiUsageMetadata) map[string]any {
	coreUsage := usageFromGemini(usage)
	if coreUsage.PromptTokens == 0 && coreUsage.CompletionTokens == 0 && coreUsage.TotalTokens == 0 && len(coreUsage.RawUsage) == 0 {
		return nil
	}
	out := map[string]any{
		"prompt_tokens":     coreUsage.PromptTokens,
		"completion_tokens": coreUsage.CompletionTokens,
		"total_tokens":      coreUsage.TotalTokens,
	}
	if coreUsage.PromptTokensDetails != nil {
		out["prompt_tokens_details"] = coreUsage.PromptTokensDetails
	}
	if coreUsage.CompletionTokensDetails != nil {
		out["completion_tokens_details"] = coreUsage.CompletionTokensDetails
	}
	if len(coreUsage.RawUsage) > 0 {
		out["raw_usage"] = coreUsage.RawUsage
	}
	return out
}

func writeOpenAIStreamChunk(out io.Writer, chunk map[string]any) error {
	body, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	// One buffer for the whole frame: an image chunk is as large as the image.
	frame := make([]byte, 0, len("data: ")+len(body)+len("\n\n"))
	frame = append(frame, "data: "...)
	frame = append(frame, body...)
	frame = append(frame, "\n\n"...)
	_, err = out.Write(frame)
	return err
}

func writeOpenAIStreamError(out io.Writer, err *core.GatewayError) error {
	if err == nil {
		return nil
	}
	return writeOpenAIStreamChunk(out, err.ToJSON())
}
