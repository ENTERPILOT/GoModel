package geminiapi

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// DecodeGenerateContentRequest parses a single Gemini generateContent request
// JSON object, returning a 400 *core.GatewayError on empty, malformed, or
// multi-value payloads.
func DecodeGenerateContentRequest(body []byte) (*GenerateContentRequest, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, core.NewInvalidRequestError("request body is empty", nil)
	}
	if trimmed[0] != '{' {
		return nil, core.NewInvalidRequestError("request body must be a JSON object", nil)
	}

	var req GenerateContentRequest
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&req); err != nil {
		return nil, core.NewInvalidRequestError("invalid request body: "+err.Error(), err)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, core.NewInvalidRequestError("request body must contain a single JSON object", nil)
	}
	return &req, nil
}

// ToChatRequest translates a Gemini GenerateContentRequest into GoModel's
// canonical *core.ChatRequest.
func ToChatRequest(model string, req *GenerateContentRequest, stream bool) (*core.ChatRequest, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("generateContent request is required", nil)
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return nil, core.NewInvalidRequestError("model is required", nil).WithParam("model")
	}
	if len(req.Contents) == 0 {
		return nil, core.NewInvalidRequestError("contents must not be empty", nil).WithParam("contents")
	}

	messages, err := convertContents(req)
	if err != nil {
		return nil, err
	}

	tools, err := convertTools(req.Tools)
	if err != nil {
		return nil, err
	}

	chat := &core.ChatRequest{
		Model:      model,
		Messages:   messages,
		Tools:      tools,
		ToolChoice: convertToolChoice(req.EffectiveToolConfig()),
		Stream:     stream,
	}
	if stream {
		chat.StreamOptions = &core.StreamOptions{IncludeUsage: true}
	}

	if err := applyGenerationConfig(chat, req.EffectiveGenerationConfig()); err != nil {
		return nil, err
	}
	return chat, nil
}

// EstimateTokens computes a deterministic heuristic input token count for
// :countTokens using UTF-8 rune count / 4 plus framing and media allowances.
func EstimateTokens(req *GenerateContentRequest) int {
	if req == nil {
		return 0
	}

	hasInput := false
	runes := 0
	framing := 0

	if sys := req.EffectiveSystemInstruction(); sys != nil && len(sys.Parts) > 0 {
		hasInput = true
		framing += 4
		for _, part := range sys.Parts {
			if part.Thought {
				continue
			}
			runes += utf8.RuneCountInString(part.Text)
		}
	}

	for _, content := range req.Contents {
		hasInput = true
		framing += 4
		for _, part := range content.Parts {
			if part.Thought {
				continue
			}
			if part.Text != "" {
				runes += utf8.RuneCountInString(part.Text)
			}
			if fc := part.GetFunctionCall(); fc != nil {
				framing += 8
				runes += utf8.RuneCountInString(fc.Name)
				if len(fc.Args) > 0 {
					if raw, err := json.Marshal(fc.Args); err == nil {
						runes += utf8.RuneCountInString(string(raw))
					}
				}
			}
			if fr := part.GetFunctionResponse(); fr != nil {
				framing += 8
				runes += utf8.RuneCountInString(fr.Name)
				runes += utf8.RuneCountInString(string(bytes.TrimSpace(fr.Response)))
			}
			if blob := part.GetInlineData(); blob != nil && blob.Data != "" {
				// Standard Gemini fixed tile budget for inline media blobs so
				// base64 length does not inflate token counts ~300x.
				framing += 258
			}
			if fd := part.GetFileData(); fd != nil {
				framing += 16
				runes += utf8.RuneCountInString(fd.EffectiveFileURI())
			}
		}
	}

	for _, tool := range req.Tools {
		for _, decl := range tool.EffectiveFunctionDeclarations() {
			hasInput = true
			framing += 16
			runes += utf8.RuneCountInString(decl.Name)
			runes += utf8.RuneCountInString(decl.Description)
			runes += utf8.RuneCountInString(string(bytes.TrimSpace(decl.effectiveParameters())))
		}
	}

	if !hasInput {
		return 0
	}
	total := framing + (runes+3)/4
	if total < 1 {
		return 1
	}
	return total
}

func convertContents(req *GenerateContentRequest) ([]core.Message, error) {
	messages := make([]core.Message, 0, len(req.Contents)+1)

	if sys := req.EffectiveSystemInstruction(); sys != nil {
		sysText, err := extractSystemText(sys)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(sysText) != "" {
			messages = append(messages, core.Message{
				Role:    "system",
				Content: sysText,
			})
		}
	}

	// Track open function call IDs per function name in FIFO order so
	// subsequent functionResponse parts without explicit IDs correlate cleanly.
	pendingToolCalls := make(map[string][]string)

	for msgIdx, content := range req.Contents {
		role := strings.ToLower(strings.TrimSpace(content.Role))
		switch role {
		case "", "user", "function", "tool":
			converted, err := convertTurnParts(msgIdx, "user", content.Parts, pendingToolCalls)
			if err != nil {
				return nil, err
			}
			messages = append(messages, converted...)
		case "model", "assistant":
			converted, err := convertTurnParts(msgIdx, "assistant", content.Parts, pendingToolCalls)
			if err != nil {
				return nil, err
			}
			messages = append(messages, converted...)
		case "system", "developer":
			sysText, err := extractSystemText(&content)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(sysText) != "" {
				messages = append(messages, core.Message{Role: role, Content: sysText})
			}
		default:
			return nil, core.NewInvalidRequestError(
				fmt.Sprintf("contents[%d].role %q is invalid; expected \"user\" or \"model\"", msgIdx, content.Role),
				nil,
			).WithParam("contents")
		}
	}

	if len(messages) == 0 {
		return nil, core.NewInvalidRequestError("contents must contain at least one non-empty message", nil).WithParam("contents")
	}
	return messages, nil
}

func extractSystemText(sys *Content) (string, error) {
	if sys == nil {
		return "", nil
	}
	texts := make([]string, 0, len(sys.Parts))
	for i, part := range sys.Parts {
		if part.Thought {
			continue
		}
		if part.GetFunctionCall() != nil || part.GetFunctionResponse() != nil || part.GetInlineData() != nil || part.GetFileData() != nil {
			return "", core.NewInvalidRequestError(
				fmt.Sprintf("systemInstruction.parts[%d] only supports text parts", i),
				nil,
			).WithParam("systemInstruction")
		}
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n"), nil
}

func convertTurnParts(msgIdx int, fallbackRole string, parts []Part, pendingToolCalls map[string][]string) ([]core.Message, error) {
	var (
		out            []core.Message
		toolMessages   []core.Message
		assistantParts []core.ContentPart
		toolCalls      []core.ToolCall
		userParts      []core.ContentPart
	)
	flushTools := func() {
		if len(toolMessages) == 0 {
			return
		}
		out = append(out, toolMessages...)
		toolMessages = nil
	}
	flushAssistant := func() {
		collapsed := collapseContentParts(assistantParts)
		if collapsed == nil && len(toolCalls) == 0 {
			assistantParts = nil
			toolCalls = nil
			return
		}
		out = append(out, core.Message{
			Role:      "assistant",
			Content:   collapsed,
			ToolCalls: toolCalls,
		})
		assistantParts = nil
		toolCalls = nil
	}
	flushUser := func() {
		if collapsed := collapseContentParts(userParts); collapsed != nil {
			out = append(out, core.Message{
				Role:    "user",
				Content: collapsed,
			})
		}
		userParts = nil
	}

	for partIdx, part := range parts {
		if part.Thought {
			continue
		}
		if fr := part.GetFunctionResponse(); fr != nil {
			// Emit an earlier in-turn assistant tool_calls turn before recording its tool output.
			if len(toolCalls) > 0 {
				flushTools()
				flushUser()
				flushAssistant()
			}
			callID := resolveToolCallID(msgIdx, partIdx, fr, pendingToolCalls)
			respContent, err := formatFunctionResponse(fr.Response)
			if err != nil {
				return nil, core.NewInvalidRequestError(
					fmt.Sprintf("contents[%d].parts[%d].functionResponse.response: %v", msgIdx, partIdx, err),
					err,
				).WithParam("contents")
			}
			toolMessages = append(toolMessages, core.Message{
				Role:       "tool",
				ToolCallID: callID,
				Content:    respContent,
			})
			continue
		}
		if fc := part.GetFunctionCall(); fc != nil {
			if len(userParts) > 0 {
				flushTools()
				flushUser()
			}
			tc, callID, name, err := buildToolCall(msgIdx, partIdx, part, fc)
			if err != nil {
				return nil, err
			}
			pendingToolCalls[name] = append(pendingToolCalls[name], callID)
			toolCalls = append(toolCalls, tc)
			continue
		}
		cp, ok, err := convertPayloadPart(msgIdx, partIdx, part)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if fallbackRole == "assistant" {
			assistantParts = append(assistantParts, cp)
			continue
		}
		if len(toolCalls) > 0 {
			flushTools()
			flushAssistant()
		}
		userParts = append(userParts, cp)
	}

	flushTools()
	flushAssistant()
	flushUser()
	return out, nil
}

func buildToolCall(msgIdx, partIdx int, part Part, fc *FunctionCall) (core.ToolCall, string, string, error) {
	name := strings.TrimSpace(fc.Name)
	if name == "" {
		return core.ToolCall{}, "", "", core.NewInvalidRequestError(
			fmt.Sprintf("contents[%d].parts[%d].functionCall.name is required", msgIdx, partIdx),
			nil,
		).WithParam("contents")
	}
	callID := strings.TrimSpace(fc.ID)
	if callID == "" {
		callID = fmt.Sprintf("call_gemini_%d_%d", msgIdx, partIdx)
	}
	tc := core.ToolCall{
		ID:   callID,
		Type: "function",
		Function: core.FunctionCall{
			Name:      name,
			Arguments: marshalFunctionArgs(fc.Args),
		},
	}
	if sig := strings.TrimSpace(part.EffectiveThoughtSignature()); sig != "" {
		if encoded, err := json.Marshal(map[string]string{"thought_signature": sig}); err == nil {
			if extra, err := (core.UnknownJSONFields{}).WithExtraContent(core.ExtraContentVendorGoogle, encoded); err == nil {
				tc.ExtraFields = extra
			}
		}
	}
	return tc, callID, name, nil
}

func resolveToolCallID(msgIdx, partIdx int, fr *FunctionResponse, pending map[string][]string) string {
	explicitID := strings.TrimSpace(fr.ID)
	name := strings.TrimSpace(fr.Name)
	if explicitID != "" {
		removePendingID(pending, name, explicitID)
		return explicitID
	}
	if name != "" {
		if queue := pending[name]; len(queue) > 0 {
			callID := queue[0]
			pending[name] = queue[1:]
			return callID
		}
	}
	return fmt.Sprintf("call_gemini_%d_%d", msgIdx, partIdx)
}

func removePendingID(pending map[string][]string, name, id string) {
	if name != "" && removeFromQueue(pending, name, id) {
		return
	}
	for k := range pending {
		if removeFromQueue(pending, k, id) {
			return
		}
	}
}

func removeFromQueue(pending map[string][]string, name, id string) bool {
	queue := pending[name]
	for i, candidate := range queue {
		if candidate == id {
			pending[name] = append(queue[:i], queue[i+1:]...)
			return true
		}
	}
	return false
}

func convertPayloadPart(msgIdx, partIdx int, part Part) (core.ContentPart, bool, error) {
	if blob := part.GetInlineData(); blob != nil {
		mimeType := strings.TrimSpace(blob.EffectiveMimeType())
		data := strings.TrimSpace(blob.Data)
		if mimeType == "" || data == "" {
			return core.ContentPart{}, false, core.NewInvalidRequestError(
				fmt.Sprintf("contents[%d].parts[%d].inlineData requires mimeType and data", msgIdx, partIdx),
				nil,
			).WithParam("contents")
		}
		lowerMIME := strings.ToLower(mimeType)
		switch {
		case strings.HasPrefix(lowerMIME, "image/"):
			return core.ContentPart{
				Type: "image_url",
				ImageURL: &core.ImageURLContent{
					URL:       "data:" + mimeType + ";base64," + data,
					MediaType: mimeType,
				},
			}, true, nil
		case strings.HasPrefix(lowerMIME, "audio/"):
			return core.ContentPart{
				Type: "input_audio",
				InputAudio: &core.InputAudioContent{
					Data:   data,
					Format: audioFormatFromMIME(lowerMIME),
				},
			}, true, nil
		case lowerMIME == "application/pdf", strings.HasPrefix(lowerMIME, "text/"):
			return core.ContentPart{
				Type: "file",
				File: &core.FileContent{
					FileData: "data:" + mimeType + ";base64," + data,
				},
			}, true, nil
		default:
			return core.ContentPart{}, false, core.NewInvalidRequestError(
				fmt.Sprintf("contents[%d].parts[%d].inlineData mimeType %q is not supported", msgIdx, partIdx, mimeType),
				nil,
			).WithParam("contents")
		}
	}

	if fd := part.GetFileData(); fd != nil {
		uri := strings.TrimSpace(fd.EffectiveFileURI())
		mimeType := strings.TrimSpace(fd.EffectiveMimeType())
		if uri == "" {
			return core.ContentPart{}, false, core.NewInvalidRequestError(
				fmt.Sprintf("contents[%d].parts[%d].fileData requires fileUri", msgIdx, partIdx),
				nil,
			).WithParam("contents")
		}
		lowerMIME := strings.ToLower(mimeType)
		lowerURI := strings.ToLower(uri)
		if strings.HasPrefix(lowerMIME, "image/") &&
			(strings.HasPrefix(lowerURI, "https://") || strings.HasPrefix(lowerURI, "http://") || strings.HasPrefix(lowerURI, "data:")) {
			return core.ContentPart{
				Type: "image_url",
				ImageURL: &core.ImageURLContent{
					URL:       uri,
					MediaType: mimeType,
				},
			}, true, nil
		}
		return core.ContentPart{}, false, core.NewInvalidRequestError(
			fmt.Sprintf("contents[%d].parts[%d].fileData with mimeType %q and uri %q is not supported", msgIdx, partIdx, mimeType, uri),
			nil,
		).WithParam("contents")
	}

	if part.Text != "" {
		return core.ContentPart{
			Type: "text",
			Text: part.Text,
		}, true, nil
	}
	return core.ContentPart{}, false, nil
}

func audioFormatFromMIME(mimeType string) string {
	switch mimeType {
	case "audio/wav", "audio/x-wav":
		return "wav"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	default:
		return strings.TrimPrefix(mimeType, "audio/")
	}
}

func collapseContentParts(parts []core.ContentPart) core.MessageContent {
	if len(parts) == 0 {
		return nil
	}
	for _, part := range parts {
		if part.Type != "text" {
			return parts
		}
	}
	if len(parts) == 1 {
		return parts[0].Text
	}
	texts := make([]string, len(parts))
	for i, part := range parts {
		texts[i] = part.Text
	}
	return strings.Join(texts, "\n")
}

func marshalFunctionArgs(args map[string]any) string {
	if len(args) == 0 {
		return "{}"
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func formatFunctionResponse(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if core.IsJSONNull(trimmed) {
		return "{}", nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return "", err
	}
	return compact.String(), nil
}

func convertTools(tools []Tool) ([]map[string]any, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	out := make([]map[string]any, 0, len(tools))
	for tIdx, tool := range tools {
		for dIdx, decl := range tool.EffectiveFunctionDeclarations() {
			name := strings.TrimSpace(decl.Name)
			if name == "" {
				return nil, core.NewInvalidRequestError(
					fmt.Sprintf("tools[%d].functionDeclarations[%d].name is required", tIdx, dIdx),
					nil,
				).WithParam("tools")
			}
			fn := map[string]any{"name": name}
			if decl.Description != "" {
				fn["description"] = decl.Description
			}
			if rawParams := bytes.TrimSpace(decl.effectiveParameters()); len(rawParams) > 0 && !core.IsJSONNull(rawParams) {
				var parsed any
				if err := json.Unmarshal(rawParams, &parsed); err != nil {
					return nil, core.NewInvalidRequestError(
						fmt.Sprintf("tools[%d].functionDeclarations[%d].parameters: %v", tIdx, dIdx, err),
						err,
					).WithParam("tools")
				}
				schemaMap, ok := parsed.(map[string]any)
				if !ok {
					return nil, core.NewInvalidRequestError(
						fmt.Sprintf("tools[%d].functionDeclarations[%d].parameters must be a JSON object", tIdx, dIdx),
						nil,
					).WithParam("tools")
				}
				fn["parameters"] = normalizeSchemaObject(schemaMap)
			}
			out = append(out, map[string]any{
				"type":     "function",
				"function": fn,
			})
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// normalizeSchemaObject lowers Gemini OpenAPI 3.0 schemas to standard
// lowercase JSON Schema accepted by OpenAI/DeepSeek/Anthropic providers.
func normalizeSchemaObject(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	out := make(map[string]any, len(schema))
	for key, val := range schema {
		switch key {
		case "nullable", "propertyOrdering":
			// Gemini/OpenAPI-only metadata unsupported by OpenAI/DeepSeek JSON Schema.
			continue
		case "type":
			switch t := val.(type) {
			case string:
				if lower, ok := normalizeSchemaTypeName(t); ok {
					out["type"] = lower
				}
			case []any:
				lowered := make([]any, 0, len(t))
				for _, elem := range t {
					if s, ok := elem.(string); ok {
						if lower, ok := normalizeSchemaTypeName(s); ok {
							lowered = append(lowered, lower)
						}
					} else {
						lowered = append(lowered, elem)
					}
				}
				if len(lowered) > 0 {
					out["type"] = lowered
				}
			default:
				out["type"] = val
			}
		case "required":
			if reqSlice, ok := val.([]any); ok && len(reqSlice) == 0 {
				continue
			}
			if val == nil {
				continue
			}
			out["required"] = val
		case "properties", "$defs", "definitions", "patternProperties":
			if childMap, ok := val.(map[string]any); ok {
				out[key] = normalizeSchemaMap(childMap)
			} else {
				out[key] = val
			}
		case "items", "additionalProperties", "not", "if", "then", "else":
			out[key] = normalizeSchemaNode(val)
		case "anyOf", "oneOf", "allOf", "prefixItems":
			if slice, ok := val.([]any); ok {
				normalized := make([]any, len(slice))
				for i, item := range slice {
					normalized[i] = normalizeSchemaNode(item)
				}
				out[key] = normalized
			} else {
				out[key] = val
			}
		default:
			out[key] = val
		}
	}

	if t, ok := out["type"].(string); ok && t == "object" {
		if props, exists := out["properties"]; !exists || props == nil {
			out["properties"] = map[string]any{}
		}
	}
	return out
}

func normalizeSchemaTypeName(raw string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return lower, lower != "" && lower != "type_unspecified"
}

func normalizeSchemaMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for name, val := range m {
		// Property names are caller-defined parameter names (e.g. "type",
		// "nullable") and must not be treated as schema keywords.
		out[name] = normalizeSchemaNode(val)
	}
	return out
}

func normalizeSchemaNode(v any) any {
	switch node := v.(type) {
	case map[string]any:
		return normalizeSchemaObject(node)
	case []any:
		out := make([]any, len(node))
		for i, item := range node {
			out[i] = normalizeSchemaNode(item)
		}
		return out
	default:
		return v
	}
}

func convertToolChoice(tc *ToolConfig) any {
	fc := tc.effectiveFunctionCallingConfig()
	if fc == nil {
		return nil
	}
	switch strings.ToUpper(strings.TrimSpace(fc.Mode)) {
	case "AUTO":
		return "auto"
	case "NONE":
		return "none"
	case "ANY":
		allowed := fc.effectiveAllowedFunctionNames()
		if len(allowed) == 1 {
			if name := strings.TrimSpace(allowed[0]); name != "" {
				return map[string]any{
					"type":     "function",
					"function": map[string]any{"name": name},
				}
			}
		}
		return "required"
	default:
		return nil
	}
}

func applyGenerationConfig(chat *core.ChatRequest, cfg *GenerationConfig) error {
	if cfg == nil {
		return nil
	}
	chat.Temperature = cfg.Temperature
	chat.TopP = cfg.effectiveTopP()
	if maxTokens := cfg.effectiveMaxOutputTokens(); maxTokens != nil {
		if *maxTokens <= 0 {
			return core.NewInvalidRequestError("maxOutputTokens must be positive", nil).
				WithParam("generationConfig.maxOutputTokens")
		}
		val := *maxTokens
		chat.MaxTokens = &val
	}
	chat.Reasoning = convertThinkingConfig(cfg.effectiveThinkingConfig())

	extra := make(map[string]json.RawMessage)
	if stops := cfg.effectiveStopSequences(); len(stops) > 0 {
		if raw, err := json.Marshal(stops); err == nil {
			extra["stop"] = raw
		}
	}
	if strings.EqualFold(strings.TrimSpace(cfg.effectiveResponseMimeType()), "application/json") {
		rf, err := buildResponseFormat(cfg.effectiveResponseSchema())
		if err != nil {
			return err
		}
		if raw, err := json.Marshal(rf); err == nil {
			extra["response_format"] = raw
		}
	}
	if len(extra) > 0 {
		chat.ExtraFields = core.UnknownJSONFieldsFromMap(extra)
	}
	return nil
}

func buildResponseFormat(rawSchema json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(rawSchema)
	if len(trimmed) == 0 || core.IsJSONNull(trimmed) {
		return map[string]any{"type": "json_object"}, nil
	}
	var parsed any
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil, core.NewInvalidRequestError("generationConfig.responseSchema: "+err.Error(), err).
			WithParam("generationConfig.responseSchema")
	}
	schemaMap, ok := parsed.(map[string]any)
	if !ok {
		return nil, core.NewInvalidRequestError("generationConfig.responseSchema must be a JSON object", nil).
			WithParam("generationConfig.responseSchema")
	}
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "response",
			"schema": normalizeSchemaObject(schemaMap),
		},
	}, nil
}

func convertThinkingConfig(tc *ThinkingConfig) *core.Reasoning {
	if tc == nil {
		return nil
	}
	if level := strings.ToLower(strings.TrimSpace(tc.effectiveThinkingLevel())); level != "" {
		switch level {
		case "none", "off", "disabled":
			return nil
		case "minimal":
			return &core.Reasoning{Effort: "low"}
		case "low", "medium", "high", "xhigh", "max":
			return &core.Reasoning{Effort: level}
		}
	}
	if budget := tc.effectiveThinkingBudget(); budget != nil {
		switch {
		case *budget == 0:
			return nil
		case *budget == -1:
			return &core.Reasoning{Effort: "medium"}
		case *budget >= 20000:
			return &core.Reasoning{Effort: "high"}
		case *budget >= 10000:
			return &core.Reasoning{Effort: "medium"}
		case *budget > 0:
			return &core.Reasoning{Effort: "low"}
		}
	}
	return nil
}
