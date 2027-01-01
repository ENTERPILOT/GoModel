package anthropic

import (
	"context"
	"net/http"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

// convertFromAnthropicResponse converts Anthropic response to core.ChatResponse
func convertFromAnthropicResponse(resp *anthropicResponse) *core.ChatResponse {
	content := extractTextContent(resp.Content)
	thinking := extractThinkingContent(resp.Content)
	toolCalls := extractToolCalls(resp.Content)

	finishReason := normalizeAnthropicStopReason(resp.StopReason)
	if finishReason == "" {
		finishReason = "stop"
	}

	usage := core.Usage{
		PromptTokens:     resp.Usage.InputTokens,
		CompletionTokens: resp.Usage.OutputTokens,
		TotalTokens:      resp.Usage.InputTokens + resp.Usage.OutputTokens,
	}
	if resp.Usage.CacheReadInputTokens > 0 {
		usage.PromptTokensDetails = &core.PromptTokensDetails{CachedTokens: resp.Usage.CacheReadInputTokens}
	}
	if resp.Usage.OutputTokensDetails.ThinkingTokens > 0 {
		usage.CompletionTokensDetails = &core.CompletionTokensDetails{ReasoningTokens: resp.Usage.OutputTokensDetails.ThinkingTokens}
	}

	rawUsage := buildAnthropicRawUsage(resp.Usage)
	if len(rawUsage) > 0 {
		usage.RawUsage = rawUsage
	}

	msg := core.ResponseMessage{
		Role:      "assistant",
		Content:   content,
		ToolCalls: toolCalls,
	}

	// Surface thinking content as reasoning_content (OpenAI-compatible format).
	if thinking != "" {
		raw, err := json.Marshal(thinking)
		if err == nil {
			msg.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
				"reasoning_content": raw,
			})
		}
	}
	// reasoning_content is the readable text only; the signatures Anthropic
	// needs back travel as replay state.
	msg.ExtraFields = withThinkingReplay(msg.ExtraFields, resp.Content)

	return &core.ChatResponse{
		ID:      resp.ID,
		Object:  "chat.completion",
		Model:   resp.Model,
		Created: time.Now().Unix(),
		Choices: []core.Choice{
			{
				Index:        0,
				Message:      msg,
				FinishReason: finishReason,
				StopSequence: resp.StopSequence,
			},
		},
		Usage: usage,
	}
}

// ChatCompletion sends a chat completion request to Anthropic
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	anthropicReq, err := convertToAnthropicRequestWithContext(ctx, req)
	if err != nil {
		return nil, err
	}
	withinRequestCeilings(ctx, anthropicReq)

	var anthropicResp anthropicResponse
	err = p.client.Do(ctx, llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  "/messages",
		Operation: llmclient.OperationChat,
		Model:     req.Model,
		Body:      anthropicReq,
	}, &anthropicResp)
	if err != nil {
		return nil, err
	}

	return convertFromAnthropicResponse(&anthropicResp), nil
}
