package bedrock

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/goccy/go-json"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brdoc "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/enterpilot/gomodel/internal/core"
)

// ChatCompletion runs a Bedrock Converse call and normalizes the result into
// an OpenAI-compatible chat response.
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	if req == nil {
		return nil, core.NewInvalidRequestError("bedrock chat request is required", nil)
	}

	parts, err := buildConverseParts(ctx, req)
	if err != nil {
		return nil, err
	}
	observation := p.beginCallObservation(ctx, req.Model, false)
	ctx = observation.ctx

	attemptStart := observation.beginAttempt()
	out, err := p.runtime.Converse(ctx, converseInput(parts))
	if err != nil && partsHaveCachePoints(parts) && isCachePointValidationError(err) {
		mappedFirstErr := mapAWSError(err)
		observation.endAttempt(attemptStart, statusCodeFromError(mappedFirstErr), mappedFirstErr)
		parts = withoutCachePoints(parts)
		attemptStart = observation.beginAttempt()
		out, err = p.runtime.Converse(ctx, converseInput(parts))
	}
	if err != nil {
		mappedErr := mapAWSError(err)
		code := statusCodeFromError(mappedErr)
		observation.endAttempt(attemptStart, code, mappedErr)
		observation.endRequest(code, mappedErr)
		return nil, mappedErr
	}
	observation.endAttempt(attemptStart, http.StatusOK, nil)
	observation.endRequest(http.StatusOK, nil)

	return convertConverseOutput(req.Model, out), nil
}

func converseInput(parts converseParts) *bedrockruntime.ConverseInput {
	return &bedrockruntime.ConverseInput{
		ModelId: parts.modelID, Messages: parts.messages, System: parts.system,
		InferenceConfig: parts.infCfg, ToolConfig: parts.toolCfg,
		OutputConfig:                 parts.outputCfg,
		AdditionalModelRequestFields: parts.additional,
	}
}

func partsHaveCachePoints(parts converseParts) bool {
	for _, block := range parts.system {
		if _, ok := block.(*brtypes.SystemContentBlockMemberCachePoint); ok {
			return true
		}
	}
	for _, message := range parts.messages {
		for _, block := range message.Content {
			if _, ok := block.(*brtypes.ContentBlockMemberCachePoint); ok {
				return true
			}
		}
	}
	return false
}

// withoutCachePoints makes the planner best-effort. If a model or regional
// endpoint rejects Bedrock cache points, the request is retried once without
// gateway-generated markers rather than failing an otherwise valid call.
func withoutCachePoints(parts converseParts) converseParts {
	clean := parts
	clean.system = make([]brtypes.SystemContentBlock, 0, len(parts.system))
	for _, block := range parts.system {
		if _, ok := block.(*brtypes.SystemContentBlockMemberCachePoint); !ok {
			clean.system = append(clean.system, block)
		}
	}
	clean.messages = make([]brtypes.Message, 0, len(parts.messages))
	for _, message := range parts.messages {
		copyMessage := message
		copyMessage.Content = make([]brtypes.ContentBlock, 0, len(message.Content))
		for _, block := range message.Content {
			if _, ok := block.(*brtypes.ContentBlockMemberCachePoint); !ok {
				copyMessage.Content = append(copyMessage.Content, block)
			}
		}
		if len(copyMessage.Content) > 0 {
			clean.messages = append(clean.messages, copyMessage)
		}
	}
	return clean
}

func isCachePointValidationError(err error) bool {
	type apiError interface {
		error
		ErrorCode() string
		ErrorMessage() string
	}
	code, message := "", err.Error()
	if apiErr, ok := errors.AsType[apiError](err); ok {
		code, message = apiErr.ErrorCode(), apiErr.ErrorMessage()
	}
	code = strings.ToLower(code)
	message = strings.ToLower(message)
	validation := strings.Contains(code, "validation") || strings.Contains(code, "badrequest")
	return validation && strings.Contains(message, "cache") &&
		(strings.Contains(message, "point") || strings.Contains(message, "minimum") || strings.Contains(message, "token"))
}

// converseParts holds the shared pieces of a Converse / ConverseStream request
// so the two API entry points can stay otherwise independent.
type converseParts struct {
	modelID   *string
	system    []brtypes.SystemContentBlock
	messages  []brtypes.Message
	infCfg    *brtypes.InferenceConfiguration
	toolCfg   *brtypes.ToolConfiguration
	outputCfg *brtypes.OutputConfig
	// additional carries the model-specific request members Converse has no
	// field for, such as Claude's thinking configuration.
	additional brdoc.Interface
}

// buildConverseParts translates a core.ChatRequest into the Bedrock Converse
// shape. Tool definitions and tool_choice are forwarded only for models that
// accept them; unsupported families will surface their own validation errors.
// ctx carries the request ceilings a thinking budget has to stay within.
func buildConverseParts(ctx context.Context, req *core.ChatRequest) (converseParts, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return converseParts{}, core.NewInvalidRequestError("bedrock chat request requires a model", nil)
	}

	claude, isClaude := claudeModel(model)
	system, messages, err := convertMessages(req.Messages, isClaude)
	if err != nil {
		return converseParts{}, err
	}

	parts := converseParts{
		modelID:  awssdk.String(model),
		messages: messages,
	}
	if len(system) > 0 {
		parts.system = system
	}

	infCfg := &brtypes.InferenceConfiguration{}
	hasInfCfg := false
	if mt := resolveMaxTokens(req); mt > 0 {
		if mt > math.MaxInt32 {
			return converseParts{}, core.NewInvalidRequestError(
				fmt.Sprintf("max_tokens %d exceeds the maximum of %d", mt, math.MaxInt32), nil)
		}
		infCfg.MaxTokens = awssdk.Int32(int32(mt))
		hasInfCfg = true
	}
	if req.Temperature != nil {
		infCfg.Temperature = awssdk.Float32(float32(*req.Temperature))
		hasInfCfg = true
	}
	if topP, ok := resolveTopP(req); ok {
		infCfg.TopP = awssdk.Float32(float32(topP))
		hasInfCfg = true
	}
	if stop := stopSequencesFromExtra(req.ExtraFields); len(stop) > 0 {
		infCfg.StopSequences = stop
		hasInfCfg = true
	}
	if hasInfCfg {
		parts.infCfg = infCfg
	}

	toolCfg, err := convertTools(req.Tools, req.ToolChoice)
	if err != nil {
		return converseParts{}, err
	}
	parts.toolCfg = toolCfg
	if toolCfg == nil {
		toolBlocksAsText(parts.messages)
	}

	if isClaude {
		applyClaudeRequest(ctx, &parts, claude, req)
	}

	if err := applyResponseFormat(&parts, req.ExtraFields); err != nil {
		return converseParts{}, err
	}

	return parts, nil
}

// convertMessages maps the conversation onto Converse turns. replayThinking
// restores the signed thinking blocks of assistant turns, which only Claude
// models take back.
func convertMessages(messages []core.Message, replayThinking bool) ([]brtypes.SystemContentBlock, []brtypes.Message, error) {
	system := make([]brtypes.SystemContentBlock, 0)
	out := make([]brtypes.Message, 0, len(messages))

	// Bedrock's Converse API requires strictly alternating user/assistant
	// turns. Two adjacent inputs with the same role (the common pattern
	// being a tool result followed by an additional user text message, or N
	// parallel tool results) must collapse into a single Bedrock turn whose
	// Content holds the union of their blocks.
	appendOrMerge := func(role brtypes.ConversationRole, content []brtypes.ContentBlock) {
		if len(content) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, content...)
			return
		}
		out = append(out, brtypes.Message{Role: role, Content: content})
	}
	// flushToolResults emits the buffered tool-result blocks (if any) as a
	// user turn and returns nil so the caller's pending slice no longer
	// aliases the emitted message's Content backing array. Returning
	// blocks[:0] would let a subsequent append silently overwrite the first
	// element of the previously emitted message.
	flushToolResults := func(blocks []brtypes.ContentBlock) []brtypes.ContentBlock {
		if len(blocks) == 0 {
			return nil
		}
		appendOrMerge(brtypes.ConversationRoleUser, blocks)
		return nil
	}

	var pendingToolResults []brtypes.ContentBlock
	for _, msg := range messages {
		if msg.Role != "tool" {
			pendingToolResults = flushToolResults(pendingToolResults)
		}
		switch msg.Role {
		case "system", "developer":
			text := core.ExtractTextContent(msg.Content)
			if text == "" {
				continue
			}
			system = append(system, &brtypes.SystemContentBlockMemberText{Value: text})
			if isGatewayCachePoint(msg.ExtraFields) {
				system = append(system, &brtypes.SystemContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}})
			}
		case "tool":
			block, err := convertToolResultMessage(msg)
			if err != nil {
				return nil, nil, err
			}
			pendingToolResults = append(pendingToolResults, block)
		case "user":
			blocks, err := convertContent(msg.Content)
			if err != nil {
				return nil, nil, err
			}
			if len(blocks) == 0 {
				continue
			}
			if isGatewayCachePoint(msg.ExtraFields) {
				blocks = append(blocks, &brtypes.ContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}})
			}
			appendOrMerge(brtypes.ConversationRoleUser, blocks)
		case "assistant":
			blocks, err := convertAssistantMessage(msg)
			if err != nil {
				return nil, nil, err
			}
			if replayThinking && len(blocks) > 0 {
				blocks = append(thinkingReplayBlocks(msg.ExtraFields), blocks...)
			}
			// A cache point is a boundary after real content, never content by
			// itself. Bedrock rejects cache-point-only messages.
			if len(blocks) > 0 && isGatewayCachePoint(msg.ExtraFields) {
				blocks = append(blocks, &brtypes.ContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}})
			}
			appendOrMerge(brtypes.ConversationRoleAssistant, blocks)
		default:
			return nil, nil, core.NewInvalidRequestError("unsupported message role: "+msg.Role, nil)
		}
	}
	flushToolResults(pendingToolResults)

	return system, out, nil
}

func isGatewayCachePoint(fields core.UnknownJSONFields) bool {
	var enabled bool
	return json.Unmarshal(fields.Lookup(core.GatewayCachePointField), &enabled) == nil && enabled
}

func convertAssistantMessage(msg core.Message) ([]brtypes.ContentBlock, error) {
	blocks := make([]brtypes.ContentBlock, 0, 1+len(msg.ToolCalls))
	if text := core.ExtractTextContent(msg.Content); text != "" {
		blocks = append(blocks, &brtypes.ContentBlockMemberText{Value: text})
	}
	for _, call := range msg.ToolCalls {
		name := strings.TrimSpace(call.Function.Name)
		if name == "" {
			return nil, core.NewInvalidRequestError("assistant tool_call.function.name is required", nil)
		}
		toolID := strings.TrimSpace(call.ID)
		if toolID == "" {
			return nil, core.NewInvalidRequestError("assistant tool_call.id is required", nil)
		}
		input, err := decodeToolArgs(call.Function.Arguments)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, &brtypes.ContentBlockMemberToolUse{
			Value: brtypes.ToolUseBlock{
				Name:      awssdk.String(name),
				ToolUseId: awssdk.String(toolID),
				Input:     toDocument(input),
			},
		})
	}
	return blocks, nil
}

func convertToolResultMessage(msg core.Message) (brtypes.ContentBlock, error) {
	toolID := strings.TrimSpace(msg.ToolCallID)
	if toolID == "" {
		return nil, core.NewInvalidRequestError("tool message is missing tool_call_id", nil)
	}
	blocks, err := convertContent(msg.Content)
	if err != nil {
		return nil, err
	}
	content := make([]brtypes.ToolResultContentBlock, 0, len(blocks))
	for _, block := range blocks {
		switch b := block.(type) {
		case *brtypes.ContentBlockMemberText:
			content = append(content, &brtypes.ToolResultContentBlockMemberText{Value: b.Value})
		case *brtypes.ContentBlockMemberImage:
			content = append(content, &brtypes.ToolResultContentBlockMemberImage{Value: b.Value})
		}
	}
	// An empty tool output is still sent as an (empty) text result.
	if len(content) == 0 {
		content = append(content, &brtypes.ToolResultContentBlockMemberText{})
	}
	return &brtypes.ContentBlockMemberToolResult{
		Value: brtypes.ToolResultBlock{
			ToolUseId: awssdk.String(toolID),
			Content:   content,
		},
	}, nil
}

// toolBlocksAsText rewrites the tool calls and tool results of earlier turns
// as plain text. Converse rejects toolUse and toolResult blocks in a request
// with no toolConfig, a toolConfig needs at least one tool, and there is no
// "none" tool choice, so declaring the tools would let the model call them.
func toolBlocksAsText(messages []brtypes.Message) {
	for i, message := range messages {
		var out []brtypes.ContentBlock // allocated at the first tool block
		for j, block := range message.Content {
			var replacement []brtypes.ContentBlock
			switch b := block.(type) {
			case *brtypes.ContentBlockMemberToolUse:
				args, _ := b.Value.Input.MarshalSmithyDocument()
				replacement = append(replacement, &brtypes.ContentBlockMemberText{Value: fmt.Sprintf(
					"Called tool %s (call id %s) with arguments: %s",
					awssdk.ToString(b.Value.Name), awssdk.ToString(b.Value.ToolUseId), args)})
			case *brtypes.ContentBlockMemberToolResult:
				replacement = append(replacement, &brtypes.ContentBlockMemberText{Value: "Result of tool call " + awssdk.ToString(b.Value.ToolUseId) + ":"})
				for _, part := range b.Value.Content {
					switch p := part.(type) {
					case *brtypes.ToolResultContentBlockMemberText:
						if prev, ok := replacement[len(replacement)-1].(*brtypes.ContentBlockMemberText); ok {
							prev.Value += "\n" + p.Value
						} else {
							replacement = append(replacement, &brtypes.ContentBlockMemberText{Value: p.Value})
						}
					case *brtypes.ToolResultContentBlockMemberImage:
						replacement = append(replacement, &brtypes.ContentBlockMemberImage{Value: p.Value})
					}
				}
			default:
				if out != nil {
					out = append(out, block)
				}
				continue
			}
			if out == nil {
				out = append(make([]brtypes.ContentBlock, 0, len(message.Content)), message.Content[:j]...)
			}
			out = append(out, replacement...)
		}
		if out != nil {
			messages[i].Content = out
		}
	}
}

func convertTools(tools []map[string]any, toolChoice any) (*brtypes.ToolConfiguration, error) {
	// Bedrock has no subset choice: declare only the allowed functions.
	// Narrow before the empty check so a subset with no declared tools is
	// rejected rather than sent without tools.
	tools, toolChoice, err := core.NarrowToAllowedTools(tools, toolChoice)
	if err != nil {
		return nil, err
	}
	if len(tools) == 0 {
		return nil, nil
	}
	// Bedrock has no ToolChoiceMemberNone; passing tools with no choice would
	// let the model auto-call. Honor an explicit "none" by suppressing tools
	// entirely, matching OpenAI semantics.
	if isToolChoiceNone(toolChoice) {
		return nil, nil
	}
	out := &brtypes.ToolConfiguration{Tools: make([]brtypes.Tool, 0, len(tools))}
	for _, tool := range tools {
		toolType, _ := tool["type"].(string)
		if toolType != "function" {
			return nil, core.NewInvalidRequestError("unsupported tool type: "+toolType, nil)
		}
		fn, ok := tool["function"].(map[string]any)
		if !ok {
			return nil, core.NewInvalidRequestError("tool.function must be an object", nil)
		}
		name, _ := fn["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, core.NewInvalidRequestError("tool.function.name is required", nil)
		}
		spec := brtypes.ToolSpecification{
			Name: awssdk.String(name),
		}
		if desc, _ := fn["description"].(string); desc != "" {
			spec.Description = awssdk.String(desc)
		}
		params, hasParams := fn["parameters"]
		if !hasParams || params == nil {
			params = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		paramsObj, ok := params.(map[string]any)
		if !ok {
			return nil, core.NewInvalidRequestError("tool.function.parameters must be an object", nil)
		}
		spec.InputSchema = &brtypes.ToolInputSchemaMemberJson{Value: toDocument(paramsObj)}
		out.Tools = append(out.Tools, &brtypes.ToolMemberToolSpec{Value: spec})
	}

	choice, err := convertToolChoice(toolChoice)
	if err != nil {
		return nil, err
	}
	out.ToolChoice = choice
	return out, nil
}

func isToolChoiceNone(choice any) bool {
	switch c := choice.(type) {
	case string:
		return strings.TrimSpace(c) == "none"
	case map[string]any:
		t, _ := c["type"].(string)
		return t == "none"
	}
	return false
}

func convertToolChoice(choice any) (brtypes.ToolChoice, error) {
	switch c := choice.(type) {
	case nil:
		return nil, nil
	case string:
		switch strings.TrimSpace(c) {
		case "", "auto":
			return &brtypes.ToolChoiceMemberAuto{}, nil
		case "required":
			return &brtypes.ToolChoiceMemberAny{}, nil
		case "none":
			return nil, nil
		default:
			return nil, core.NewInvalidRequestError("unsupported tool_choice value: "+c, nil)
		}
	case map[string]any:
		t, _ := c["type"].(string)
		switch t {
		case "auto":
			return &brtypes.ToolChoiceMemberAuto{}, nil
		case "required", "any":
			return &brtypes.ToolChoiceMemberAny{}, nil
		case "function":
			fn, _ := c["function"].(map[string]any)
			name, _ := fn["name"].(string)
			if strings.TrimSpace(name) == "" {
				return nil, core.NewInvalidRequestError("tool_choice.function.name is required", nil)
			}
			return &brtypes.ToolChoiceMemberTool{
				Value: brtypes.SpecificToolChoice{Name: awssdk.String(name)},
			}, nil
		case "none":
			return nil, nil
		}
	}
	return nil, core.NewInvalidRequestError("unsupported tool_choice", nil)
}

// toDocument wraps an arbitrary Go value into the Bedrock document.Interface
// used by Converse for free-form JSON fields (tool input, tool schemas).
func toDocument(v any) brdoc.Interface {
	return brdoc.NewLazyDocument(v)
}

// resolveMaxTokens returns the caller-requested output token cap, falling back
// to OpenAI's max_completion_tokens (e.g. reasoning-model API style) when
// max_tokens is omitted. Returns 0 when neither is present so the caller can
// leave InferenceConfiguration.MaxTokens unset.
func resolveMaxTokens(req *core.ChatRequest) int {
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		return *req.MaxTokens
	}
	if raw := req.ExtraFields.Lookup("max_completion_tokens"); len(raw) > 0 {
		var n int
		if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// resolveTopP extracts top_p from the typed request field, falling back to the
// catch-all map for older internal callers that still carry it as an extra.
func resolveTopP(req *core.ChatRequest) (float64, bool) {
	if req.TopP != nil {
		return *req.TopP, true
	}
	raw := req.ExtraFields.Lookup("top_p")
	if len(raw) == 0 {
		return 0, false
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, false
	}
	return v, true
}

func decodeToolArgs(raw string) (any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}, nil
	}
	var out any
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, core.NewInvalidRequestError("tool_call.function.arguments must be valid JSON: "+err.Error(), err)
	}
	return out, nil
}

func convertConverseOutput(model string, out *bedrockruntime.ConverseOutput) *core.ChatResponse {
	resp := &core.ChatResponse{
		ID:       fmt.Sprintf("bedrock-%d", time.Now().UnixNano()),
		Object:   "chat.completion",
		Model:    model,
		Provider: providerName,
		Created:  time.Now().Unix(),
	}

	msg := core.ResponseMessage{Role: "assistant"}
	var textParts []string
	var reasoning reasoningState

	if out.Output != nil {
		if mem, ok := out.Output.(*brtypes.ConverseOutputMemberMessage); ok {
			for i, block := range mem.Value.Content {
				switch b := block.(type) {
				case *brtypes.ContentBlockMemberText:
					if b.Value != "" {
						textParts = append(textParts, b.Value)
					}
				case *brtypes.ContentBlockMemberToolUse:
					call, err := convertToolUseToCall(b.Value)
					if err == nil {
						msg.ToolCalls = append(msg.ToolCalls, call)
					}
				case *brtypes.ContentBlockMemberReasoningContent:
					reasoning.addBlock(i, b.Value)
				}
			}
		}
	}
	msg.Content = strings.Join(textParts, "\n\n")
	msg.ExtraFields = reasoning.messageFields()

	resp.Choices = []core.Choice{{
		Index:        0,
		Message:      msg,
		FinishReason: mapStopReason(out.StopReason, len(msg.ToolCalls) > 0),
	}}

	if out.Usage != nil {
		resp.Usage = core.Usage{
			PromptTokens:     int(awssdk.ToInt32(out.Usage.InputTokens)),
			CompletionTokens: int(awssdk.ToInt32(out.Usage.OutputTokens)),
			TotalTokens:      int(awssdk.ToInt32(out.Usage.TotalTokens)),
		}
		if raw := bedrockUsageExtras(out.Usage); len(raw) > 0 {
			resp.Usage.RawUsage = raw
		}
	}

	return resp
}

func convertToolUseToCall(use brtypes.ToolUseBlock) (core.ToolCall, error) {
	args := "{}"
	if use.Input != nil {
		// MarshalSmithyDocument returns canonical JSON for the input value,
		// which is what the OpenAI tool_calls.function.arguments field expects.
		if buf, err := use.Input.MarshalSmithyDocument(); err == nil && len(buf) > 0 {
			args = string(buf)
		}
	}
	return core.ToolCall{
		ID:   awssdk.ToString(use.ToolUseId),
		Type: "function",
		Function: core.FunctionCall{
			Name:      awssdk.ToString(use.Name),
			Arguments: args,
		},
	}, nil
}

// mapStopReason normalizes Bedrock StopReason to OpenAI finish_reason values.
// hasToolCalls allows distinguishing a tool_use stop that produced calls
// (mapped to tool_calls) from a malformed stream that did not.
func mapStopReason(sr brtypes.StopReason, hasToolCalls bool) string {
	switch sr {
	case brtypes.StopReasonEndTurn, brtypes.StopReasonStopSequence:
		return "stop"
	case brtypes.StopReasonMaxTokens, brtypes.StopReasonModelContextWindowExceeded:
		return "length"
	case brtypes.StopReasonToolUse:
		if hasToolCalls {
			return "tool_calls"
		}
		return string(sr)
	case brtypes.StopReasonGuardrailIntervened, brtypes.StopReasonContentFiltered:
		return "content_filter"
	case "":
		return "stop"
	default:
		return string(sr)
	}
}

func bedrockUsageExtras(u *brtypes.TokenUsage) map[string]any {
	if u == nil {
		return nil
	}
	out := make(map[string]any)
	if u.CacheReadInputTokens != nil {
		out["cache_read_input_tokens"] = int(*u.CacheReadInputTokens)
	}
	if u.CacheWriteInputTokens != nil {
		// cache_creation_input_tokens is the canonical key the Anthropic
		// mappers read (and what the anthropic provider emits); keep the
		// legacy write key for external consumers of RawUsage.
		out["cache_creation_input_tokens"] = int(*u.CacheWriteInputTokens)
		out["cache_write_input_tokens"] = int(*u.CacheWriteInputTokens)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// stopSequencesFromExtra maps the OpenAI-compatible stop field (a string or an
// array of strings, carried in the request's extra fields) to Converse
// inferenceConfig.stopSequences. Empty or malformed values yield no sequences.
func stopSequencesFromExtra(extraFields core.UnknownJSONFields) []string {
	raw := strings.TrimSpace(string(extraFields.Lookup("stop")))
	if raw == "" || raw == "null" {
		return nil
	}
	switch raw[0] {
	case '"':
		var single string
		if err := json.Unmarshal([]byte(raw), &single); err != nil || single == "" {
			return nil
		}
		return []string{single}
	case '[':
		var list []string
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil
		}
		sequences := make([]string, 0, len(list))
		for _, item := range list {
			if item != "" {
				sequences = append(sequences, item)
			}
		}
		return sequences
	default:
		return nil
	}
}
