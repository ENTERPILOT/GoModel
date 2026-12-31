package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// defaultMaxTokensEnvVar overrides the fallback applied when callers omit
// max_tokens. Anthropic requires the field on every /v1/messages request, so
// GoModel injects this value to keep the OpenAI-compatible surface lenient.
const defaultMaxTokensEnvVar = "ANTHROPIC_DEFAULT_MAX_TOKENS" //nolint:gosec // G101: env var name, not a credential.

// fallbackMaxTokens is the safe default used when the env var is unset or
// invalid.
const fallbackMaxTokens = 4096

var invalidDefaultMaxTokensWarnOnce sync.Once

// resolveMaxTokens reads the output limit in either Chat Completions
// spelling: max_tokens, or max_completion_tokens, which OpenAI clients send
// for reasoning models and which virtual-model params keep as written.
// Anthropic requires a limit, so neither falls back to the default.
func resolveMaxTokens(req *core.ChatRequest) int {
	if req.MaxTokens != nil {
		return *req.MaxTokens
	}
	if raw := req.ExtraFields.Lookup("max_completion_tokens"); len(raw) > 0 {
		var limit int
		if err := json.Unmarshal(raw, &limit); err == nil && limit > 0 {
			return limit
		}
	}
	return resolveDefaultMaxTokens()
}

func resolveDefaultMaxTokens() int {
	raw := strings.TrimSpace(os.Getenv(defaultMaxTokensEnvVar))
	if raw == "" {
		return fallbackMaxTokens
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		invalidDefaultMaxTokensWarnOnce.Do(func() {
			slog.Warn("invalid "+defaultMaxTokensEnvVar+"; using fallback",
				"value", raw, "fallback", fallbackMaxTokens)
		})
		return fallbackMaxTokens
	}
	return n
}

// applyAnthropicThinkingWithContext configures thinking and effort on dst from src.
// Adaptive-thinking models (Opus 4.6+) use adaptive thinking with
// output_config.effort. Older models use manual thinking with budget_tokens.
// Effort "none" turns thinking off where the model allows it, and asks a
// model that always thinks for its lowest positive effort; omitting thinking
// there would run the model's default effort instead.
func applyAnthropicThinkingWithContext(ctx context.Context, dst *anthropicRequest, src *core.ChatRequest, traits core.ModelRuntimeTraits) {
	thinking, ok := thinkingForTraits(ctx, traits, src)
	if !ok {
		return
	}
	thinks := thinking.Type != "disabled"
	if thinking.Type == "enabled" && forcesAnthropicToolUse(dst.ToolChoice) {
		// Manual extended thinking is rejected together with tool_choice "any"
		// or "tool". Adaptive thinking is not: forced tool use is supported,
		// and output_config.effort still applies to the tool call. Models that
		// reject forced tool use entirely are already relaxed to "auto".
		slog.Info("thinking left out: manual thinking cannot force tool use", "model", src.Model)
		return
	}
	dst.Thinking = &anthropicThinking{
		Type:         thinking.Type,
		BudgetTokens: thinking.BudgetTokens,
		Display:      thinking.Display,
	}
	if !thinks {
		return
	}
	if thinking.Effort != "" {
		dst.OutputConfig = &anthropicOutputConfig{Effort: thinking.Effort}
	}
	if budget := thinking.BudgetTokens; budget > 0 && dst.MaxTokens <= budget {
		adjusted := budget + thinkingAnswerRoom
		slog.Info("MaxTokens adjusted for extended thinking",
			"original", dst.MaxTokens, "adjusted", adjusted)
		dst.MaxTokens = adjusted
	}
	dropSamplingForThinking(dst)
}

func forcesAnthropicToolUse(choice *anthropicToolChoice) bool {
	if choice == nil {
		return false
	}
	return choice.Type == "any" || choice.Type == "tool"
}

// dropSamplingForThinking removes the sampling values Anthropic rejects while
// thinking is active: a temperature other than 1 and a top_p below 0.95.
func dropSamplingForThinking(req *anthropicRequest) {
	if req.Temperature != nil && *req.Temperature != 1.0 {
		slog.Warn("temperature overridden to nil; extended thinking requires temperature=1",
			"original_temperature", *req.Temperature)
		req.Temperature = nil
	}
	if req.TopP != nil && *req.TopP < 0.95 {
		slog.Warn("top_p overridden to nil; extended thinking requires top_p>=0.95",
			"original_top_p", *req.TopP)
		req.TopP = nil
	}
}

// reasoningThinkingWithTraits returns the thinking block traits specify for
// effort, and the output_config effort that goes with adaptive thinking. The
// block is nil when the request should carry none.
func reasoningThinkingWithTraits(traits core.ModelRuntimeTraits, effort string) (*anthropicThinking, string) {
	if traits.ThinkingMode == core.ThinkingUnsupported {
		return nil, ""
	}
	if effort == "none" || effort == "off" {
		if traits.ThinkingMode == core.ThinkingDefaultOn {
			return &anthropicThinking{Type: "disabled"}, ""
		}
		if traits.ThinkingMode != core.ThinkingAlwaysOn {
			return nil, ""
		}
		effort = traits.AcceptedEfforts.LowestPositive()
	}
	if traits.ThinkingStyle == core.ThinkingStyleAdaptive {
		var normalized string
		if traits.AcceptedEfforts != 0 {
			mapped, keep := traits.ClampEffort(effort)
			if !keep {
				return nil, ""
			}
			if traits.AcceptedEfforts.Has(core.EffortBit(mapped)) {
				normalized = mapped
			} else {
				normalized = normalizeEffort(mapped)
				if remapped, keep := traits.ClampEffort(normalized); keep {
					normalized = remapped
				}
			}
		} else {
			normalized = supportedEffortForTraits(traits, normalizeEffort(effort))
		}
		return &anthropicThinking{Type: "adaptive"}, normalized
	}
	return &anthropicThinking{Type: "enabled", BudgetTokens: reasoningEffortToBudgetTokens(effort)}, ""
}

// reasoningEffortToBudgetTokens maps effort to a thinking budget for legacy
// (manual-thinking) models. The "xhigh" and "max" levels are adaptive-thinking
// features (Opus 4.6+) that legacy models do not support, so they are capped at
// the "high" budget rather than inflating budget_tokens — and max_tokens with
// it — beyond what legacy models can emit.
func reasoningEffortToBudgetTokens(effort string) int {
	switch normalizeEffort(effort) {
	case "medium":
		return 10000
	case "high", "xhigh", "max":
		return 20000
	default:
		return 5000
	}
}

// thinkingDisplaySummarized is the thinking.display value that returns
// readable thinking text.
const thinkingDisplaySummarized = "summarized"

// applyReasoningSummaryWithTraits asks for summarized thinking text when the
// client requested a reasoning summary. It never turns thinking on: a request
// with no thinking block gets one only on a model that thinks anyway, and a
// disabled block is left alone.
func applyReasoningSummaryWithTraits(req *anthropicRequest, traits core.ModelRuntimeTraits) {
	switch {
	case req.Thinking == nil:
		if traits.ThinkingMode == core.ThinkingDefaultOn || traits.ThinkingMode == core.ThinkingAlwaysOn {
			if traits.ThinkingStyle == core.ThinkingStyleAdaptive {
				req.Thinking = &anthropicThinking{Type: "adaptive", Display: thinkingDisplaySummarized}
			} else {
				budget := reasoningEffortToBudgetTokens("medium")
				if traits.MinThinkingBudget > 0 && int(traits.MinThinkingBudget) > budget {
					budget = int(traits.MinThinkingBudget)
				}
				req.Thinking = &anthropicThinking{Type: "enabled", BudgetTokens: budget, Display: thinkingDisplaySummarized}
			}
		}
	case req.Thinking.Type != "disabled":
		req.Thinking.Display = thinkingDisplaySummarized
	}
}

// wantsReasoningSummary reports whether the client asked for a reasoning
// summary (OpenAI Responses reasoning.summary "auto", "concise" or
// "detailed"). Anthropic has one summary level, so any of them selects it.
func wantsReasoningSummary(req *core.ChatRequest) bool {
	if req.Reasoning == nil {
		return false
	}
	summary := strings.ToLower(strings.TrimSpace(req.Reasoning.Summary))
	return summary != "" && summary != "none"
}

func convertOpenAIToolsToAnthropic(tools []map[string]any) ([]anthropicTool, error) {
	out := make([]anthropicTool, 0, len(tools))
	for _, tool := range tools {
		toolType, _ := tool["type"].(string)
		if toolType != "function" {
			return nil, core.NewInvalidRequestError("unsupported tool type", nil)
		}

		function, ok := tool["function"].(map[string]any)
		if !ok {
			return nil, core.NewInvalidRequestError("tool.function must be an object", nil)
		}

		name, _ := function["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, core.NewInvalidRequestError("tool.function.name is required", nil)
		}

		description, _ := function["description"].(string)
		inputSchema, hasParameters := function["parameters"]
		if !hasParameters || inputSchema == nil {
			inputSchema = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		} else {
			schema, ok := inputSchema.(map[string]any)
			if !ok {
				return nil, core.NewInvalidRequestError("tool.function.parameters must be an object", nil)
			}
			if schemaType, ok := schema["type"].(string); ok && schemaType != "" && schemaType != "object" {
				return nil, core.NewInvalidRequestError("tool.function.parameters must define an object schema", nil)
			}
			inputSchema = schema
		}

		cacheControl, err := anthropicCacheControlFromValue(tool["cache_control"])
		if err != nil {
			return nil, err
		}
		// strict tools are held to the same schema subset as structured
		// outputs, so the schema gets the same sanitizing.
		strict, _ := function["strict"].(bool)
		schema := inputSchema.(map[string]any)
		if strict {
			schema = sanitizeAnthropicSchema(schema)
		}
		out = append(out, anthropicTool{
			Name:         name,
			Description:  description,
			InputSchema:  schema,
			Strict:       strict,
			CacheControl: cacheControl,
		})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func convertOpenAIToolChoiceToAnthropic(choice any) (*anthropicToolChoice, bool, error) {
	switch c := choice.(type) {
	case nil:
		return nil, false, nil
	case string:
		switch strings.TrimSpace(c) {
		case "", "auto":
			return &anthropicToolChoice{Type: "auto"}, false, nil
		case "required":
			return &anthropicToolChoice{Type: "any"}, false, nil
		case "none":
			return nil, true, nil
		default:
			return nil, false, core.NewInvalidRequestError("unsupported tool_choice value", nil)
		}
	case map[string]any:
		choiceType, _ := c["type"].(string)
		switch choiceType {
		case "auto", "any":
			return &anthropicToolChoice{Type: choiceType}, false, nil
		case "none":
			return nil, true, nil
		case "function":
			if function, ok := c["function"].(map[string]any); ok {
				name, _ := function["name"].(string)
				if strings.TrimSpace(name) != "" {
					return &anthropicToolChoice{Type: "tool", Name: name}, false, nil
				}
			}
			return nil, false, core.NewInvalidRequestError("tool_choice.function.name is required", nil)
		case "tool":
			name, _ := c["name"].(string)
			if name == "" {
				if function, ok := c["function"].(map[string]any); ok {
					name, _ = function["name"].(string)
				}
			}
			if strings.TrimSpace(name) == "" {
				return nil, false, core.NewInvalidRequestError("tool_choice.name is required", nil)
			}
			return &anthropicToolChoice{Type: "tool", Name: name}, false, nil
		default:
			return nil, false, core.NewInvalidRequestError("unsupported tool_choice type", nil)
		}
	default:
		return nil, false, core.NewInvalidRequestError("tool_choice must be a string or object", nil)
	}
}

func applyParallelToolCalls(choice *anthropicToolChoice, parallelToolCalls *bool) *anthropicToolChoice {
	if choice == nil || parallelToolCalls == nil || *parallelToolCalls {
		return choice
	}

	out := *choice
	disableParallelToolUse := true
	out.DisableParallelToolUse = &disableParallelToolUse
	return &out
}

func parseToolCallArguments(arguments string) (any, error) {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return map[string]any{}, nil
	}

	var parsed any
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	if err := decoder.Decode(&parsed); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("tool arguments must contain exactly one JSON object")
		}
		return nil, err
	}
	if _, ok := parsed.(map[string]any); !ok {
		return nil, fmt.Errorf("tool arguments must be a JSON object")
	}
	return parsed, nil
}

func buildAnthropicMessageContent(msg core.Message) (any, error) {
	const maxToolCallsPerMessage = 1024

	if msg.Role == "tool" {
		toolUseID := strings.TrimSpace(msg.ToolCallID)
		if toolUseID == "" {
			return nil, core.NewInvalidRequestError("tool message is missing tool_call_id", nil)
		}
		cacheControl, err := anthropicCacheControlFromExtra(msg.ExtraFields)
		if err != nil {
			return nil, err
		}
		extra, err := anthropicExtraContentFrom(msg.ExtraFields)
		if err != nil {
			return nil, err
		}
		// Tool results may carry images (screenshots, image files read by a
		// tool); Anthropic accepts text and image blocks inside tool_result,
		// so structured content is forwarded as blocks rather than flattened.
		content, err := convertMessageContentToAnthropic(msg.Content)
		if err != nil {
			return nil, err
		}
		return []anthropicContentBlock{
			{
				Type:         "tool_result",
				ToolUseID:    toolUseID,
				Content:      content,
				IsError:      extra.IsError,
				CacheControl: cacheControl,
			},
		}, nil
	}

	content, err := convertMessageContentToAnthropic(msg.Content)
	if err != nil {
		return nil, err
	}
	content, err = prependThinkingBlocks(msg, content)
	if err != nil {
		return nil, err
	}
	if len(msg.ToolCalls) == 0 {
		return content, nil
	}
	if len(msg.ToolCalls) > maxToolCallsPerMessage {
		return nil, core.NewInvalidRequestError("too many tool calls in message", nil)
	}

	blocks := make([]anthropicContentBlock, 0, len(msg.ToolCalls)+1)
	switch c := content.(type) {
	case string:
		if strings.TrimSpace(c) != "" {
			blocks = append(blocks, anthropicContentBlock{
				Type: "text",
				Text: c,
			})
		}
	case []anthropicContentBlock:
		blocks = append(blocks, c...)
	}
	for _, toolCall := range msg.ToolCalls {
		toolCallID := providers.ResponsesFunctionCallCallID(strings.TrimSpace(toolCall.ID))
		toolName := strings.TrimSpace(toolCall.Function.Name)
		if toolName == "" {
			return nil, core.NewInvalidRequestError("tool_call.function.name is required", nil)
		}
		input, err := parseToolCallArguments(toolCall.Function.Arguments)
		if err != nil {
			return nil, err
		}
		cacheControl, err := anthropicCacheControlFromExtra(toolCall.ExtraFields)
		if err != nil {
			return nil, err
		}
		if len(cacheControl) == 0 {
			cacheControl, err = anthropicCacheControlFromExtra(toolCall.Function.ExtraFields)
			if err != nil {
				return nil, err
			}
		}
		blocks = append(blocks, anthropicContentBlock{
			Type:         "tool_use",
			ID:           toolCallID,
			Name:         toolName,
			Input:        input,
			CacheControl: cacheControl,
		})
	}
	return blocks, nil
}

// anthropicExtraContent is the extra_content.anthropic object the Anthropic
// Messages ingress attaches to canonical messages.
type anthropicExtraContent struct {
	ThinkingBlocks []anthropicContentBlock `json:"thinking_blocks"`
	IsError        bool                    `json:"is_error"`
}

func anthropicExtraContentFrom(fields core.UnknownJSONFields) (anthropicExtraContent, error) {
	var extra anthropicExtraContent
	raw := fields.ExtraContent(core.ExtraContentVendorAnthropic)
	if len(raw) == 0 {
		return extra, nil
	}
	if err := json.Unmarshal(raw, &extra); err != nil {
		return extra, core.NewInvalidRequestError("invalid extra_content.anthropic payload", err)
	}
	return extra, nil
}

// prependThinkingBlocks restores the thinking blocks the Anthropic ingress
// preserved on an assistant message. They must lead the content, unchanged,
// so a thinking-enabled tool-use turn can continue; Anthropic ignores them
// on models other than the one that produced them.
func prependThinkingBlocks(msg core.Message, content any) (any, error) {
	if msg.Role != "assistant" {
		return content, nil
	}
	extra, err := anthropicExtraContentFrom(msg.ExtraFields)
	if err != nil {
		return nil, err
	}
	thinking := signedThinkingBlocks(extra.ThinkingBlocks)
	if len(thinking) == 0 {
		return content, nil
	}
	blocks := make([]anthropicContentBlock, 0, len(thinking)+1)
	blocks = append(blocks, thinking...)
	switch c := content.(type) {
	case string:
		if strings.TrimSpace(c) != "" {
			blocks = append(blocks, anthropicContentBlock{Type: "text", Text: c})
		}
	case []anthropicContentBlock:
		blocks = append(blocks, c...)
	}
	return blocks, nil
}

// signedThinkingBlocks keeps the replayed blocks Anthropic can accept back.
// Anthropic rejects a thinking block whose signature it did not mint — a
// missing one with "signature: Field required", any other with "Invalid
// signature" — so reasoning another provider produced (which the Messages
// dialect surfaces as a thinking block with an empty signature) is dropped
// here instead of failing the whole turn. Redacted blocks carry opaque data
// rather than a signature and are always kept.
func signedThinkingBlocks(blocks []anthropicContentBlock) []anthropicContentBlock {
	kept := make([]anthropicContentBlock, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "thinking" && strings.TrimSpace(block.Signature) == "" {
			continue
		}
		kept = append(kept, block)
	}
	return kept
}

// convertToAnthropicRequest converts core.ChatRequest to Anthropic format.
func convertToAnthropicRequest(req *core.ChatRequest) (*anthropicRequest, error) {
	return convertToAnthropicRequestWithContext(context.Background(), req)
}

func convertToAnthropicRequestWithContext(ctx context.Context, req *core.ChatRequest) (*anthropicRequest, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("anthropic chat request is required", nil)
	}
	dropUnsupportedVerbosity(req.ExtraFields)
	traits := core.ResolveModelTraits(ctx, "anthropic", req.Model)

	anthropicReq := &anthropicRequest{
		Model:         req.Model,
		Messages:      make([]anthropicMessage, 0, len(req.Messages)),
		Temperature:   req.Temperature,
		TopP:          resolveAnthropicTopP(req),
		Stream:        req.Stream,
		StopSequences: stopSequencesFromExtra(req.ExtraFields),
	}
	cacheControl, err := anthropicCacheControlFromExtra(req.ExtraFields)
	if err != nil {
		return nil, err
	}
	anthropicReq.CacheControl = cacheControl

	anthropicReq.MaxTokens = resolveMaxTokens(req)

	dropUnsupportedSamplingParameters(anthropicReq, traits)
	if traits.Sampling != core.SamplingFull {
		dropConflictingSamplingParameter(anthropicReq)
	}

	// Anthropic has no subset choice: declare only the allowed functions.
	reqTools, reqToolChoice, err := core.NarrowToAllowedTools(req.Tools, req.ToolChoice)
	if err != nil {
		return nil, err
	}
	tools, err := convertOpenAIToolsToAnthropic(reqTools)
	if err != nil {
		return nil, err
	}
	anthropicReq.Tools = tools
	var forcedToolInstruction string
	if toolChoice, disableTools, err := convertOpenAIToolChoiceToAnthropic(reqToolChoice); err != nil {
		return nil, err
	} else if err := validateAnthropicToolChoice(toolChoice, anthropicReq.Tools, disableTools); err != nil {
		return nil, err
	} else if disableTools {
		if len(anthropicReq.Tools) > 0 && hasToolHistory(req.Messages) {
			// Anthropic rejects tool_use/tool_result blocks when no tools are
			// declared, so keep them and disable calling via tool_choice.
			anthropicReq.ToolChoice = &anthropicToolChoice{Type: "none"}
		} else {
			anthropicReq.Tools = nil
		}
	} else if len(anthropicReq.Tools) > 0 {
		if toolChoice == nil && req.ParallelToolCalls != nil && !*req.ParallelToolCalls {
			toolChoice = &anthropicToolChoice{Type: "auto"}
		}
		toolChoice, forcedToolInstruction = relaxForcedToolChoice(toolChoice, req.Model, traits)
		toolChoice = applyParallelToolCalls(toolChoice, req.ParallelToolCalls)
		anthropicReq.ToolChoice = toolChoice
	}

	applyAnthropicThinkingWithContext(ctx, anthropicReq, req, traits)

	conversationStarted := false
	allowMidTurnSystem := traits.Has(core.TraitMidTurnSystemMessages)
	for _, msg := range req.Messages {
		// "developer" is OpenAI's newer name for "system"; Anthropic rejects it.
		if msg.Role == "system" || msg.Role == "developer" {
			systemContent, err := buildAnthropicSystemContent(msg.Content)
			if err != nil {
				return nil, err
			}
			// Leading system messages belong in the top-level system field.
			// Mid-conversation ones stay in place on models that accept the
			// role, preserving their position and cache_control breakpoints;
			// older models get the historical hoist into the system prompt.
			if conversationStarted && allowMidTurnSystem {
				if !isEmptyAnthropicSystemContent(systemContent) {
					anthropicReq.Messages = append(anthropicReq.Messages, anthropicMessage{
						Role:    "system",
						Content: systemContent,
					})
				}
				continue
			}
			anthropicReq.System = appendAnthropicSystemContent(anthropicReq.System, systemContent)
			continue
		}
		conversationStarted = true

		content, err := buildAnthropicMessageContent(msg)
		if err != nil {
			return nil, normalizeAnthropicRequestError(err)
		}
		role := msg.Role
		if role == "tool" {
			role = "user"
		}
		anthropicReq.Messages = append(anthropicReq.Messages, anthropicMessage{
			Role:    role,
			Content: content,
		})
	}

	if forcedToolInstruction != "" {
		anthropicReq.System = appendAnthropicSystemContent(anthropicReq.System, forcedToolInstruction)
	}

	if err := applyAnthropicResponseFormat(anthropicReq, req.ExtraFields); err != nil {
		return nil, err
	}

	return anthropicReq, nil
}

// dropUnsupportedSamplingParameters removes temperature and top_p for models
// that reject them outright (Opus 4.7 onward and the Claude 5 generation).
// The values are logged so operators can see the client intent that was
// discarded; failing the request would break every OpenAI SDK default.
func dropUnsupportedSamplingParameters(req *anthropicRequest, traits core.ModelRuntimeTraits) {
	if traits.Sampling != core.SamplingNone || (req.Temperature == nil && req.TopP == nil) {
		return
	}
	attrs := []any{"model", req.Model}
	if req.Temperature != nil {
		attrs = append(attrs, "temperature", *req.Temperature)
	}
	if req.TopP != nil {
		attrs = append(attrs, "top_p", *req.TopP)
	}
	slog.Warn("dropping sampling parameters the model does not accept", attrs...)
	req.Temperature = nil
	req.TopP = nil
}

// dropConflictingSamplingParameter drops top_p when the caller sent both
// temperature and top_p. Anthropic documents the two as mutually exclusive
// ("we generally recommend altering temperature or top_p, but not both") and
// every current model answers a request carrying both with a 400
// ("`temperature` and `top_p` cannot both be specified for this model"), so an
// OpenAI SDK that fills in both defaults could not reach Anthropic at all.
// temperature is kept because it is the parameter OpenAI clients actually vary
// and the one Anthropic's own guidance treats as primary.
func dropConflictingSamplingParameter(req *anthropicRequest) {
	if req.Temperature == nil || req.TopP == nil {
		return
	}
	slog.Warn("dropping top_p; Anthropic accepts only one of temperature and top_p",
		"model", req.Model, "temperature", *req.Temperature, "top_p", *req.TopP)
	req.TopP = nil
}

// relaxForcedToolChoice downgrades tool_choice "any" and "tool" to "auto" on
// models that reject forced tool use (TraitForcedToolChoiceRejected).
// Anthropic's documented replacement is "auto" plus a prompt instruction
// naming the tool, so the returned instruction is appended to the system
// prompt to preserve the caller's intent as closely as the provider allows.
func relaxForcedToolChoice(choice *anthropicToolChoice, model string, traits core.ModelRuntimeTraits) (*anthropicToolChoice, string) {
	if choice == nil || !traits.Has(core.TraitForcedToolChoiceRejected) {
		return choice, ""
	}
	var instruction string
	switch choice.Type {
	case "any":
		instruction = "You must respond by calling one of the provided tools."
	case "tool":
		instruction = "You must respond by calling the tool named " + strconv.Quote(choice.Name) + "."
	default:
		return choice, ""
	}
	slog.Warn("tool_choice downgraded to auto; model rejects forced tool use",
		"model", model, "tool_choice", choice.Type, "tool", choice.Name)
	relaxed := *choice
	relaxed.Type = "auto"
	relaxed.Name = ""
	return &relaxed, instruction
}

// convertResponsesRequestToAnthropic converts a canonical Responses request by
// first mapping it onto shared chat semantics and then translating that semantic
// request into Anthropic's native message payload.
func convertResponsesRequestToAnthropic(req *core.ResponsesRequest) (*anthropicRequest, error) {
	anthropicReq, _, err := convertResponsesRequestToAnthropicWithToolNames(req)
	return anthropicReq, err
}

func convertResponsesRequestToAnthropicWithToolNames(req *core.ResponsesRequest) (*anthropicRequest, *providers.ResponsesToolNameMap, error) {
	return convertResponsesRequestToAnthropicWithToolNamesContext(context.Background(), req)
}

func convertResponsesRequestToAnthropicWithToolNamesContext(ctx context.Context, req *core.ResponsesRequest) (*anthropicRequest, *providers.ResponsesToolNameMap, error) {
	if req == nil {
		return nil, nil, core.NewInvalidRequestError("anthropic responses request is required", nil)
	}

	chatReq, toolNames, err := providers.ConvertResponsesRequestToChatWithToolNames(req)
	if err != nil {
		return nil, nil, err
	}
	anthropicReq, err := convertToAnthropicRequestWithContext(ctx, chatReq)
	if err != nil {
		return nil, nil, err
	}
	return anthropicReq, toolNames, nil
}

// convertDecodedBatchItemToAnthropic translates a canonical known batch item
// using the same semantic mapping path as normal chat and responses requests.
func convertDecodedBatchItemToAnthropic(decoded *core.DecodedBatchItemRequest) (*anthropicRequest, error) {
	if decoded == nil {
		return nil, core.NewInvalidRequestError("decoded anthropic batch request is required", nil)
	}

	return core.DispatchDecodedBatchItem(decoded, core.DecodedBatchItemHandlers[*anthropicRequest]{
		Chat: func(req *core.ChatRequest) (*anthropicRequest, error) {
			if req == nil {
				return nil, core.NewInvalidRequestError("anthropic chat request is required", nil)
			}
			if req.Stream {
				return nil, core.NewInvalidRequestError("streaming is not supported for native batch", nil)
			}
			params, err := convertToAnthropicRequest(req)
			if err != nil {
				return nil, err
			}
			params.Stream = false
			return params, nil
		},
		Responses: func(req *core.ResponsesRequest) (*anthropicRequest, error) {
			if req == nil {
				return nil, core.NewInvalidRequestError("anthropic responses request is required", nil)
			}
			if req.Stream {
				return nil, core.NewInvalidRequestError("streaming is not supported for native batch", nil)
			}
			if providers.ResponsesToolChoiceSelectsNamespaceTool(req.ToolChoice, req.Tools) {
				return nil, core.NewInvalidRequestError("tool_choice selects a namespace tool, which Anthropic batches do not support", nil)
			}
			// Batch results cannot carry a tool-name map, so omit namespace tools.
			batchReq := *req
			batchReq.Tools = nonNamespaceTools(req.Tools)
			params, err := convertResponsesRequestToAnthropic(&batchReq)
			if err != nil {
				return nil, err
			}
			params.Stream = false
			return params, nil
		},
		Embeddings: func(*core.EmbeddingRequest) (*anthropicRequest, error) {
			return nil, core.NewInvalidRequestError("anthropic does not support native embedding batches", nil)
		},
		Default: func(decoded *core.DecodedBatchItemRequest) (*anthropicRequest, error) {
			return nil, core.NewInvalidRequestError(fmt.Sprintf("unsupported anthropic batch url: %s", decoded.Endpoint), nil)
		},
	})
}

func nonNamespaceTools(tools []map[string]any) []map[string]any {
	return slices.DeleteFunc(slices.Clone(tools), func(tool map[string]any) bool {
		toolType, _ := tool["type"].(string)
		return strings.TrimSpace(toolType) == "namespace"
	})
}

func appendAnthropicSystemText(existing, next string) string {
	if next == "" {
		return existing
	}
	if existing == "" {
		return next
	}
	return existing + "\n\n" + next
}

func appendAnthropicSystemContent(existing, next any) any {
	if isEmptyAnthropicSystemContent(next) {
		return existing
	}
	if isEmptyAnthropicSystemContent(existing) {
		return next
	}

	if existingText, ok := existing.(string); ok {
		if nextText, ok := next.(string); ok {
			return appendAnthropicSystemText(existingText, nextText)
		}
	}

	blocks := make([]anthropicContentBlock, 0)
	blocks = append(blocks, anthropicSystemBlocks(existing)...)
	blocks = append(blocks, anthropicSystemBlocks(next)...)
	if len(blocks) == 0 {
		return nil
	}
	return blocks
}

func isEmptyAnthropicSystemContent(content any) bool {
	switch c := content.(type) {
	case nil:
		return true
	case string:
		return c == ""
	case []anthropicContentBlock:
		return len(c) == 0
	default:
		return false
	}
}

func anthropicSystemBlocks(content any) []anthropicContentBlock {
	switch c := content.(type) {
	case string:
		if c == "" {
			return nil
		}
		return []anthropicContentBlock{{Type: "text", Text: c}}
	case []anthropicContentBlock:
		return c
	default:
		return nil
	}
}

func buildAnthropicSystemContent(content any) (any, error) {
	if !core.HasStructuredContent(content) {
		text := core.ExtractTextContent(content)
		if text == "" {
			return nil, nil
		}
		return text, nil
	}

	parts, ok := core.NormalizeContentParts(content)
	if !ok {
		return nil, core.NewInvalidRequestError("unsupported anthropic chat content format", nil)
	}

	blocks := make([]anthropicContentBlock, 0, len(parts))
	hasCacheControl := false
	for _, part := range parts {
		if part.Type != "text" {
			return nil, core.NewInvalidRequestError("anthropic system messages only support text content", nil)
		}
		if part.Text == "" {
			continue
		}
		cacheControl, err := anthropicCacheControlFromExtra(part.ExtraFields)
		if err != nil {
			return nil, err
		}
		if len(cacheControl) > 0 {
			hasCacheControl = true
		}
		blocks = append(blocks, anthropicContentBlock{
			Type:         "text",
			Text:         part.Text,
			CacheControl: cacheControl,
		})
	}
	if len(blocks) == 0 {
		return nil, nil
	}
	if !hasCacheControl {
		return core.ExtractTextContent(parts), nil
	}
	return blocks, nil
}

func anthropicCacheControlFromExtra(extraFields core.UnknownJSONFields) (json.RawMessage, error) {
	return validatedAnthropicCacheControlJSON(extraFields.Lookup("cache_control"))
}

func anthropicCacheControlFromValue(value any) (json.RawMessage, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, core.NewInvalidRequestError("anthropic cache_control must be an object", err)
	}
	return validatedAnthropicCacheControlJSON(raw)
}

func validatedAnthropicCacheControlJSON(raw json.RawMessage) (json.RawMessage, error) {
	validated, err := core.CloneOptionalJSONObject(raw)
	if err != nil {
		return nil, core.NewInvalidRequestError("anthropic cache_control must be an object", nil)
	}
	return validated, nil
}

// resolveAnthropicReasoningEffort returns the requested reasoning effort,
// accepting both the OpenAI Responses-style reasoning object and the Chat
// Completions reasoning_effort string carried in extra fields. A non-empty
// object effort wins when both are present; an empty object expresses no
// effort intent, so the string form still applies. Values are trimmed and
// lowercased so spellings like "High" map to the intended level.
func resolveAnthropicReasoningEffort(req *core.ChatRequest) string {
	if req.Reasoning != nil {
		if effort := normalizeEffortInput(req.Reasoning.Effort); effort != "" {
			return effort
		}
	}

	raw := bytes.TrimSpace(req.ExtraFields.Lookup("reasoning_effort"))
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var effort string
	if err := json.Unmarshal(raw, &effort); err != nil {
		return ""
	}
	return normalizeEffortInput(effort)
}

// normalizeEffortInput canonicalizes a user-supplied effort spelling so the
// exact-match effort mapping does not downgrade values like " HIGH " to "low".
func normalizeEffortInput(effort string) string {
	return strings.ToLower(strings.TrimSpace(effort))
}

func resolveAnthropicTopP(req *core.ChatRequest) *float64 {
	if req.TopP != nil {
		return req.TopP
	}

	raw := bytes.TrimSpace(req.ExtraFields.Lookup("top_p"))
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var topP float64
	if err := json.Unmarshal(raw, &topP); err != nil {
		return nil
	}
	return &topP
}

// stopSequencesFromExtra maps the OpenAI-compatible stop field (a string or an
// array of strings, carried in the request's extra fields) to Anthropic's
// stop_sequences. Empty or malformed values yield no sequences.
func stopSequencesFromExtra(extraFields core.UnknownJSONFields) []string {
	raw := bytes.TrimSpace(extraFields.Lookup("stop"))
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}

	switch raw[0] {
	case '"':
		var single string
		if err := json.Unmarshal(raw, &single); err != nil || single == "" {
			return nil
		}
		return []string{single}
	case '[':
		var list []string
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil
		}
		sequences := make([]string, 0, len(list))
		for _, item := range list {
			if item != "" {
				sequences = append(sequences, item)
			}
		}
		if len(sequences) == 0 {
			return nil
		}
		return sequences
	default:
		return nil
	}
}

func convertMessageContentToAnthropic(content any) (any, error) {
	if !core.HasStructuredContent(content) {
		return core.ExtractTextContent(content), nil
	}

	parts, ok := core.NormalizeContentParts(content)
	if !ok {
		return nil, core.NewInvalidRequestError("unsupported anthropic chat content format", nil)
	}

	blocks := make([]anthropicContentBlock, 0, len(parts))
	for _, part := range parts {
		cacheControl, err := anthropicCacheControlFromExtra(part.ExtraFields)
		if err != nil {
			return nil, err
		}
		switch part.Type {
		case "text":
			if part.Text == "" {
				continue
			}
			blocks = append(blocks, anthropicContentBlock{
				Type:         "text",
				Text:         part.Text,
				CacheControl: cacheControl,
			})
		case "image_url":
			if part.ImageURL == nil || part.ImageURL.URL == "" {
				return nil, core.NewInvalidRequestError("anthropic image content requires image_url.url", nil)
			}
			source, err := anthropicImageSource(part.ImageURL.URL, part.ImageURL.MediaType)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, anthropicContentBlock{
				Type:         "image",
				Source:       source,
				CacheControl: cacheControl,
			})
		case "file":
			source, err := anthropicDocumentSource(part.File)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, anthropicContentBlock{
				Type:         "document",
				Source:       source,
				Title:        strings.TrimSpace(part.File.Filename),
				CacheControl: cacheControl,
			})
		case "input_audio":
			return nil, core.NewInvalidRequestError("anthropic chat does not support input_audio content", nil)
		default:
			return nil, core.NewInvalidRequestError("unsupported anthropic chat content part type: "+part.Type, nil)
		}
	}
	if len(blocks) == 0 {
		return "", nil
	}
	return blocks, nil
}

func anthropicImageSource(raw, mediaTypeHint string) (*anthropicContentSource, error) {
	if strings.HasPrefix(raw, "data:") {
		comma := strings.IndexByte(raw, ',')
		if comma < 0 {
			return nil, core.NewInvalidRequestError("invalid anthropic image data URL", nil)
		}

		meta := raw[len("data:"):comma]
		tokens := strings.Split(meta, ";")
		mediaType := strings.TrimSpace(tokens[0])
		if mediaType == "" {
			mediaType = strings.TrimSpace(mediaTypeHint)
		}

		hasBase64 := false
		for _, token := range tokens[1:] {
			if strings.EqualFold(strings.TrimSpace(token), "base64") {
				hasBase64 = true
				break
			}
		}
		if !hasBase64 {
			return nil, core.NewInvalidRequestError("anthropic image data URL must be base64-encoded", nil)
		}

		if mediaType == "" {
			return nil, core.NewInvalidRequestError("anthropic image data URL is missing a media type", nil)
		}
		if !isAllowedAnthropicImageMediaType(mediaType) {
			return nil, core.NewInvalidRequestError("anthropic image media type is not supported: "+mediaType, nil)
		}

		data := raw[comma+1:]
		if data == "" {
			return nil, core.NewInvalidRequestError("anthropic image data URL is missing image data", nil)
		}

		return &anthropicContentSource{
			Type:      "base64",
			MediaType: mediaType,
			Data:      data,
		}, nil
	}

	parsed, err := url.Parse(raw)
	if err != nil || !parsed.IsAbs() || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, core.NewInvalidRequestError("anthropic chat image_url must be a data: URL or http/https URL", nil)
	}

	return &anthropicContentSource{
		Type: "url",
		URL:  raw,
	}, nil
}

// anthropicDocumentSource maps a canonical file part onto an Anthropic
// document source: a provider file_id, a base64 data: URL (PDF stays base64,
// plain text is decoded into a text source), or an http(s) URL.
func anthropicDocumentSource(file *core.FileContent) (*anthropicContentSource, error) {
	if !core.ValidFilePayload(file) {
		return nil, core.NewInvalidRequestError("anthropic document content requires file.file_data, file.file_url, or file.file_id", nil)
	}
	if fileID := strings.TrimSpace(file.FileID); fileID != "" {
		return &anthropicContentSource{Type: "file", FileID: fileID}, nil
	}
	if fileURL := strings.TrimSpace(file.FileURL); fileURL != "" {
		return anthropicURLDocumentSource(fileURL, "anthropic file.file_url must be an http/https URL")
	}
	raw := strings.TrimSpace(file.FileData)
	if strings.HasPrefix(raw, "data:") {
		comma := strings.IndexByte(raw, ',')
		if comma < 0 {
			return nil, core.NewInvalidRequestError("invalid anthropic document data URL", nil)
		}
		tokens := strings.Split(raw[len("data:"):comma], ";")
		mediaType := strings.ToLower(strings.TrimSpace(tokens[0]))
		hasBase64 := false
		for _, token := range tokens[1:] {
			if strings.EqualFold(strings.TrimSpace(token), "base64") {
				hasBase64 = true
				break
			}
		}
		data := raw[comma+1:]
		if data == "" {
			return nil, core.NewInvalidRequestError("anthropic document data URL is missing file data", nil)
		}
		switch {
		case mediaType == "application/pdf" && hasBase64:
			return &anthropicContentSource{Type: "base64", MediaType: mediaType, Data: data}, nil
		case mediaType == "text/plain" || strings.HasPrefix(mediaType, "text/"):
			text := data
			if hasBase64 {
				decoded, err := base64.StdEncoding.DecodeString(data)
				if err != nil {
					return nil, core.NewInvalidRequestError("anthropic document data URL is not valid base64", err)
				}
				text = string(decoded)
			} else if unescaped, err := url.PathUnescape(data); err == nil {
				text = unescaped
			}
			return &anthropicContentSource{Type: "text", MediaType: "text/plain", Data: text}, nil
		default:
			return nil, core.NewInvalidRequestError("anthropic document media type is not supported: "+mediaType, nil)
		}
	}
	// Remote URLs in file_data are accepted leniently for clients that never
	// adopted file_url.
	return anthropicURLDocumentSource(raw, "anthropic file.file_data must be a data: URL or http/https URL")
}

// anthropicURLDocumentSource builds a url document source, rejecting anything
// that is not an absolute http(s) URL with the given message.
func anthropicURLDocumentSource(raw, rejectMessage string) (*anthropicContentSource, error) {
	parsed, err := url.Parse(raw)
	if err != nil || !parsed.IsAbs() || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, core.NewInvalidRequestError(rejectMessage, nil)
	}
	return &anthropicContentSource{Type: "url", URL: raw}, nil
}

func isAllowedAnthropicImageMediaType(mediaType string) bool {
	_, ok := allowedAnthropicImageMediaTypes[strings.ToLower(strings.TrimSpace(mediaType))]
	return ok
}

func normalizeAnthropicRequestError(err error) error {
	if gatewayErr, ok := err.(*core.GatewayError); ok {
		return gatewayErr
	}
	message := "invalid tool_call.function.arguments JSON"
	if err != nil && strings.TrimSpace(err.Error()) != "" {
		message = err.Error()
	}
	return core.NewInvalidRequestError(message, err)
}

// hasToolHistory reports whether the conversation already contains tool calls
// or tool results, which Anthropic only accepts alongside declared tools.
func hasToolHistory(messages []core.Message) bool {
	for _, msg := range messages {
		if msg.Role == "tool" || len(msg.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

func validateAnthropicToolChoice(toolChoice *anthropicToolChoice, tools []anthropicTool, disableTools bool) error {
	if disableTools || toolChoice == nil || len(tools) > 0 {
		return nil
	}
	return core.NewInvalidRequestError("tool_choice requires at least one tool", nil)
}

func prefixAnthropicBatchItemError(index int, err error) error {
	if gatewayErr, ok := errors.AsType[*core.GatewayError](err); ok {
		prefixed := *gatewayErr
		prefixed.Message = fmt.Sprintf("batch item %d: %s", index, gatewayErr.Message)
		return &prefixed
	}
	return core.NewInvalidRequestError(fmt.Sprintf("batch item %d: %v", index, err), err)
}

// supportsSystemRoleMessages reports whether the target model accepts
// {"role": "system"} messages inside the messages array according to its
// ModelRuntimeTraits.
func supportsSystemRoleMessages(model string) bool {
	return core.CompileModelRuntimeTraits("anthropic", model, nil).Has(core.TraitMidTurnSystemMessages)
}
