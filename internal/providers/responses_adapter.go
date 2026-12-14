package providers

import (
	"context"
	"fmt"
	"io"
	"maps"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// ChatProvider is the minimal interface needed by the shared Responses-to-Chat adapter.
// Any provider that supports ChatCompletion and StreamChatCompletion can use the
// ResponsesViaChat and StreamResponsesViaChat helpers to implement the Responses API.
type ChatProvider interface {
	ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error)
	StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error)
}

// ConvertResponsesRequestToChat converts a ResponsesRequest to a ChatRequest.
// It also validates the supported Responses input shapes and returns an error
// when the request cannot be converted safely.
func ConvertResponsesRequestToChat(req *core.ResponsesRequest) (*core.ChatRequest, error) {
	chatReq, _, err := ConvertResponsesRequestToChatWithToolNames(req)
	return chatReq, err
}

// ConvertResponsesRequestToChatWithToolNames is the same conversion as
// ConvertResponsesRequestToChat, also returning the per-request map from
// flattened Chat tool names back to their Responses namespace and name.
func ConvertResponsesRequestToChatWithToolNames(req *core.ResponsesRequest) (*core.ChatRequest, *ResponsesToolNameMap, error) {
	if req == nil {
		return nil, nil, core.NewInvalidRequestError("responses request is required", nil)
	}
	if err := validateResponsesRequestForChatTranslation(req); err != nil {
		return nil, nil, err
	}
	tools, toolNames := normalizeResponsesToolsForChat(req.Tools)
	toolChoice := normalizeResponsesToolChoiceForChat(req.ToolChoice, toolNames)
	// Checked before the cleanup below, which clears the choice when no
	// function tool is declared: a required subset must fail, not vanish.
	if names, _, ok := core.AllowedToolsChoice(toolChoice); ok && len(names) == 0 {
		return nil, nil, core.NewInvalidRequestError("tool_choice.allowed_tools.tools must list at least one function tool", nil)
	}
	parallelToolCalls := req.ParallelToolCalls
	// Chat Completions providers reject tool_choice and parallel_tool_calls
	// without tools, so drop them whenever no translatable tool remains,
	// including when the caller sent none at all.
	if len(tools) == 0 {
		// An allowed_tools subset is rejected instead of dropped: no function
		// it names can be sent, and dropping it would widen the choice.
		if _, _, ok := core.AllowedToolsChoice(toolChoice); ok {
			return nil, nil, core.NewInvalidRequestError("tool_choice.allowed_tools.tools must list at least one declared function", nil)
		}
		toolChoice = nil
		parallelToolCalls = nil
	} else {
		toolChoice = dropUnavailableResponsesToolChoice(toolChoice, tools)
	}

	chatReq := &core.ChatRequest{
		Model:             req.Model,
		Provider:          req.Provider,
		Messages:          make([]core.Message, 0),
		Tools:             tools,
		ToolChoice:        toolChoice,
		ParallelToolCalls: parallelToolCalls,
		Temperature:       req.Temperature,
		TopP:              req.TopP,
		Stream:            req.Stream,
		StreamOptions:     cloneStreamOptions(req.StreamOptions),
		Reasoning:         req.Reasoning,
		User:              req.User,
		ServiceTier:       req.ServiceTier,
		ExtraFields:       core.CloneUnknownJSONFields(req.ExtraFields),
	}

	if req.MaxOutputTokens != nil {
		chatReq.MaxTokens = req.MaxOutputTokens
	}

	textFields, err := responsesTextToChatExtraFields(req.Text)
	if err != nil {
		return nil, nil, err
	}
	if chatReq.ExtraFields, err = core.MergeUnknownJSONFields(chatReq.ExtraFields, textFields); err != nil {
		return nil, nil, err
	}

	if req.Instructions != "" {
		chatReq.Messages = append(chatReq.Messages, core.Message{
			Role:    "system",
			Content: req.Instructions,
		})
	}

	messages, err := convertResponsesInputToMessagesWithToolNames(req.Input, toolNames)
	if err != nil {
		return nil, nil, err
	}
	chatReq.Messages = append(chatReq.Messages, messages...)

	if toolNames != nil && len(toolNames.byFlat) == 0 {
		toolNames = nil
	}
	return chatReq, toolNames, nil
}

func validateResponsesRequestForChatTranslation(req *core.ResponsesRequest) error {
	if strings.TrimSpace(req.PreviousResponseID) != "" {
		return unsupportedResponsesChatTranslationField("previous_response_id")
	}
	if req.Conversation != nil {
		return unsupportedResponsesChatTranslationField("conversation")
	}
	if err := validateResponsesIncludeForChatTranslation(req.Include); err != nil {
		return err
	}
	if req.Prompt != nil {
		return unsupportedResponsesChatTranslationField("prompt")
	}
	if strings.TrimSpace(req.Truncation) != "" {
		return unsupportedResponsesChatTranslationField("truncation")
	}
	if strings.TrimSpace(req.PromptCacheRetention) != "" {
		return unsupportedResponsesChatTranslationField("prompt_cache_retention")
	}
	if req.ContextManagement != nil {
		return unsupportedResponsesChatTranslationField("context_management")
	}
	if req.TopLogprobs != nil {
		return unsupportedResponsesChatTranslationField("top_logprobs")
	}
	if strings.TrimSpace(req.SafetyIdentifier) != "" {
		return unsupportedResponsesChatTranslationField("safety_identifier")
	}
	return nil
}

// responsesIncludeOutputLogprobs asks for token logprobs on output text. It is
// the only include value that requests real model output rather than an
// annotation on a provider-hosted item, so it is rejected for the same reason
// top_logprobs is.
const responsesIncludeOutputLogprobs = "message.output_text.logprobs"

// validateResponsesIncludeForChatTranslation accepts the Responses "include"
// field for chat-translated providers. include only asks for extra annotations
// on response items; it never changes what the model does. Chat translation
// cannot produce those items — unsupported hosted tools are omitted during
// translation, and encrypted reasoning has no chat equivalent — so the
// annotations are simply absent, exactly as they are for a native provider
// that does not support them. Unrecognized values are dropped too: a stricter
// allowlist would break clients again every time OpenAI adds a value, and no
// include value can make a response wrong.
func validateResponsesIncludeForChatTranslation(include []string) error {
	for _, value := range include {
		if strings.TrimSpace(value) == responsesIncludeOutputLogprobs {
			return unsupportedResponsesChatTranslationField("include")
		}
	}
	return nil
}

// responsesTextToChatExtraFields maps the Responses "text" settings onto the
// equivalent Chat Completions fields. text.format becomes response_format and
// text.verbosity passes through unchanged; both are emitted as passthrough
// members so existing provider handling (e.g. Gemini response_format) applies.
// Plain text output produces no fields. Anything that cannot be translated
// faithfully (an unknown format type or text option) returns an error rather
// than silently dropping the caller's intent.
func responsesTextToChatExtraFields(text any) (map[string]json.RawMessage, error) {
	if text == nil {
		return nil, nil
	}
	textMap, ok := text.(map[string]any)
	if !ok {
		return nil, unsupportedResponsesChatTranslationField("text")
	}

	additions := make(map[string]json.RawMessage)
	for key, value := range textMap {
		switch key {
		case "format":
			responseFormat, err := responsesTextFormatToChatResponseFormat(value)
			if err != nil {
				return nil, err
			}
			if responseFormat != nil {
				additions["response_format"] = responseFormat
			}
		case "verbosity":
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			additions["verbosity"] = raw
		default:
			return nil, unsupportedResponsesChatTranslationField("text")
		}
	}
	if len(additions) == 0 {
		return nil, nil
	}
	return additions, nil
}

// responsesTextFormatToChatResponseFormat converts a Responses text.format into
// a Chat Completions response_format. Plain text yields nil (chat default). The
// Responses API places json_schema fields directly on the format object, while
// Chat nests them under a json_schema member.
func responsesTextFormatToChatResponseFormat(format any) (json.RawMessage, error) {
	if format == nil {
		return nil, nil
	}
	formatMap, ok := format.(map[string]any)
	if !ok {
		return nil, unsupportedResponsesChatTranslationField("text")
	}

	formatType, _ := formatMap["type"].(string)
	switch strings.TrimSpace(formatType) {
	case "", "text":
		return nil, nil
	case "json_object":
		return json.Marshal(map[string]any{"type": "json_object"})
	case "json_schema":
		jsonSchema := make(map[string]any, len(formatMap))
		for k, v := range formatMap {
			if k == "type" {
				continue
			}
			jsonSchema[k] = v
		}
		return json.Marshal(map[string]any{
			"type":        "json_schema",
			"json_schema": jsonSchema,
		})
	default:
		return nil, unsupportedResponsesChatTranslationField("text")
	}
}

func unsupportedResponsesChatTranslationField(field string) error {
	return core.NewInvalidRequestError(
		fmt.Sprintf("responses field %q is only supported by native Responses providers; use an OpenAI-compatible provider or passthrough for this request", field),
		nil,
	)
}

func cloneStreamOptions(src *core.StreamOptions) *core.StreamOptions {
	if src == nil {
		return nil
	}
	cloned := *src
	return &cloned
}

func normalizeResponsesToolForChat(tool map[string]any) map[string]any {
	if len(tool) == 0 {
		return tool
	}

	toolType, _ := tool["type"].(string)
	if strings.TrimSpace(toolType) != "function" {
		return maps.Clone(tool)
	}
	if _, ok := tool["function"].(map[string]any); ok {
		return maps.Clone(tool)
	}

	normalized := maps.Clone(tool)
	function := map[string]any{}
	for _, key := range []string{"name", "description", "parameters", "strict"} {
		if value, ok := normalized[key]; ok {
			function[key] = value
			delete(normalized, key)
		}
	}
	if len(function) == 0 {
		return normalized
	}

	normalized["function"] = function
	return normalized
}

func normalizeResponsesToolChoiceForChat(choice any, toolNames *ResponsesToolNameMap) any {
	if choiceString, ok := choice.(string); ok {
		switch choiceString := strings.TrimSpace(choiceString); choiceString {
		case "auto", "required", "none":
			return choiceString
		default:
			return nil
		}
	}

	choiceMap, ok := choice.(map[string]any)
	if !ok {
		return nil
	}

	choiceType, _ := choiceMap["type"].(string)
	switch choiceType := strings.TrimSpace(choiceType); choiceType {
	case "auto", "required", "none":
		return choiceType
	case "function":
		return normalizeResponsesFunctionToolChoiceForChat(choiceMap, toolNames)
	case "allowed_tools":
		return normalizeResponsesAllowedToolsForChat(choiceMap, toolNames)
	default:
		// A hosted-tool choice cannot be honored by Chat Completions. Dropping
		// the choice lets the downstream model use any translatable function
		// tools without forwarding an invalid provider-specific object.
		return nil
	}
}

// normalizeResponsesFunctionToolChoiceForChat maps a Responses function choice
// onto the Chat Completions shape, flattening a namespaced selection with the
// same scheme as namespace tools. A choice for an unmapped namespaced tool is
// dropped, as is a malformed one.
func normalizeResponsesFunctionToolChoiceForChat(choiceMap map[string]any, toolNames *ResponsesToolNameMap) any {
	normalized := maps.Clone(choiceMap)
	namespace, _ := normalized["namespace"].(string)
	delete(normalized, "namespace")

	if function, ok := normalized["function"].(map[string]any); ok {
		function = maps.Clone(function)
		normalized["function"] = function
		if innerNamespace, _ := function["namespace"].(string); strings.TrimSpace(innerNamespace) != "" {
			namespace = innerNamespace
		}
		delete(function, "namespace")

		name, _ := function["name"].(string)
		if strings.TrimSpace(namespace) != "" {
			flat, ok := resolveNamespacedToolChoiceName(toolNames, namespace, name)
			if !ok {
				return nil
			}
			function["name"] = flat
		} else if flat, ok := resolveBareNamespacedToolChoiceName(toolNames, name); ok {
			function["name"] = flat
		}
		return normalized
	}

	name, hasName := normalized["name"]
	if !hasName {
		return normalized
	}
	delete(normalized, "name")
	if strings.TrimSpace(namespace) != "" {
		nameString, _ := name.(string)
		flat, ok := resolveNamespacedToolChoiceName(toolNames, namespace, nameString)
		if !ok {
			return nil
		}
		name = flat
	} else if nameString, ok := name.(string); ok {
		if flat, resolved := resolveBareNamespacedToolChoiceName(toolNames, nameString); resolved {
			name = flat
		}
	}
	normalized["function"] = map[string]any{"name": name}
	return normalized
}

func resolveNamespacedToolChoiceName(toolNames *ResponsesToolNameMap, namespace, name string) (string, bool) {
	namespace = strings.TrimSpace(namespace)
	name = strings.TrimSpace(name)
	if namespace == "" || name == "" || toolNames == nil {
		return "", false
	}
	if flat, ok := toolNames.bySource[ResponsesToolName{Namespace: namespace, Name: name}]; ok {
		return flat, true
	}
	return "", false
}

// resolveBareNamespacedToolChoiceName resolves a choice that names a namespace
// member without a namespace field when exactly one declared member carries
// that original name and no flat function claims it.
func resolveBareNamespacedToolChoiceName(toolNames *ResponsesToolNameMap, name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" || toolNames == nil {
		return "", false
	}
	if toolNames.hasFlatTool(name) {
		return "", false
	}
	match := ""
	for flat, tool := range toolNames.byFlat {
		if tool.Name != name {
			continue
		}
		if match != "" {
			return "", false
		}
		match = flat
	}
	return match, match != ""
}

// normalizeResponsesAllowedToolsForChat converts a Responses allowed_tools
// choice, {"type": "allowed_tools", "mode": ..., "tools": [{"type": "function",
// "name": ...}]}, to the Chat Completions shape {"type": "allowed_tools",
// "allowed_tools": {"mode": ..., "tools": [{"type": "function", "function":
// {"name": ...}}]}}. Entries for hosted tools have no chat equivalent and are
// left out; ConvertResponsesRequestToChat rejects a choice with no function
// left, and each adapter honors or rejects the rest, so the choice is never
// dropped and the model never gets every declared tool.
func normalizeResponsesAllowedToolsForChat(choice map[string]any, toolNames *ResponsesToolNameMap) map[string]any {
	if existing, ok := choice["allowed_tools"].(map[string]any); ok {
		normalizedChoice := maps.Clone(choice)
		normalizedSpec := maps.Clone(existing)
		entries, _ := existing["tools"].([]any)
		tools := normalizeAllowedToolEntries(entries, toolNames, true)
		normalizedSpec["tools"] = tools
		normalizedChoice["allowed_tools"] = normalizedSpec
		return normalizedChoice
	}

	entries, _ := choice["tools"].([]any)
	tools := normalizeAllowedToolEntries(entries, toolNames, false)
	spec := map[string]any{"tools": tools}
	if mode, ok := choice["mode"]; ok {
		spec["mode"] = mode
	}
	return map[string]any{"type": "allowed_tools", "allowed_tools": spec}
}

func normalizeAllowedToolEntries(entries []any, toolNames *ResponsesToolNameMap, chatShape bool) []any {
	tools := make([]any, 0, len(entries))
	for _, raw := range entries {
		entry, _ := raw.(map[string]any)
		if entryType, _ := entry["type"].(string); strings.TrimSpace(entryType) != "function" {
			continue
		}
		name, _ := entry["name"].(string)
		namespace, _ := entry["namespace"].(string)
		function, hasFunction := entry["function"].(map[string]any)
		if hasFunction {
			if name == "" {
				name, _ = function["name"].(string)
			}
			if innerNamespace, _ := function["namespace"].(string); strings.TrimSpace(innerNamespace) != "" {
				namespace = innerNamespace
			}
		}
		if strings.TrimSpace(namespace) != "" {
			flat, ok := resolveNamespacedToolChoiceName(toolNames, namespace, name)
			if !ok {
				continue
			}
			name = flat
		} else if flat, ok := resolveBareNamespacedToolChoiceName(toolNames, name); ok {
			name = flat
		} else if toolNames != nil && !toolNames.hasFlatTool(name) {
			continue
		}
		if strings.TrimSpace(name) == "" {
			continue
		}
		if chatShape {
			cloned := maps.Clone(entry)
			if hasFunction {
				normalizedFunction := maps.Clone(function)
				normalizedFunction["name"] = name
				delete(normalizedFunction, "namespace")
				cloned["function"] = normalizedFunction
			}
			delete(cloned, "namespace")
			delete(cloned, "name")
			tools = append(tools, cloned)
			continue
		}
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": name}})
	}
	return tools
}

func dropUnavailableResponsesToolChoice(choice any, tools []map[string]any) any {
	choiceMap, ok := choice.(map[string]any)
	if !ok || choiceMap["type"] != "function" {
		return choice
	}
	function, ok := choiceMap["function"].(map[string]any)
	if !ok {
		return choice
	}
	name, ok := function["name"].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return choice
	}

	for _, tool := range tools {
		toolFunction, ok := tool["function"].(map[string]any)
		if ok && toolFunction["name"] == name {
			return choice
		}
	}
	return nil
}

// ResponsesViaChat implements the Responses API by converting to/from Chat format.
// providerName attributes errors raised here, before the router stamps the
// response with its provider.
func ResponsesViaChat(ctx context.Context, p ChatProvider, req *core.ResponsesRequest, providerName string) (*core.ResponsesResponse, error) {
	chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(req)
	if err != nil {
		return nil, err
	}

	chatResp, err := p.ChatCompletion(ctx, chatReq)
	if err != nil {
		return nil, err
	}
	if chatResp == nil {
		return nil, core.NewEmptyProviderResponseError(providerName)
	}
	if len(chatResp.Choices) == 0 {
		return nil, core.NewNoChoicesProviderError(providerName)
	}

	return ConvertChatResponseToResponses(chatResp, toolNames), nil
}

// StreamResponsesViaChat implements streaming Responses API by converting to/from Chat format.
func StreamResponsesViaChat(ctx context.Context, p ChatProvider, req *core.ResponsesRequest, providerName string) (io.ReadCloser, error) {
	chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(req)
	if err != nil {
		return nil, err
	}
	if core.GetEnforceReturningUsageData(ctx) {
		if chatReq.StreamOptions == nil {
			chatReq.StreamOptions = &core.StreamOptions{}
		}
		chatReq.StreamOptions.IncludeUsage = true
	}

	stream, err := p.StreamChatCompletion(ctx, chatReq)
	if err != nil {
		return nil, err
	}

	return NewOpenAIResponsesStreamConverter(stream, req.Model, providerName, toolNames), nil
}
