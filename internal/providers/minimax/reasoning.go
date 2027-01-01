package minimax

import (
	"context"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

const (
	reasoningSplitKey   = "reasoning_split"
	reasoningContentKey = "reasoning_content"
	reasoningDetailsKey = "reasoning_details"
)

func isReasoningModel(model string) bool {
	return isReasoningModelWithContext(context.Background(), model)
}

func isReasoningModelWithContext(ctx context.Context, model string) bool {
	return core.ResolveModelTraits(ctx, "minimax", model).ThinkingStyle == core.ThinkingStyleSplit
}

func adaptChatRequest(req *core.ChatRequest) *core.ChatRequest {
	return adaptChatRequestWithContext(context.Background(), req)
}

func adaptChatRequestWithContext(ctx context.Context, req *core.ChatRequest) *core.ChatRequest {
	if req == nil || !isReasoningModelWithContext(ctx, req.Model) || req.ExtraFields.Lookup(reasoningSplitKey) != nil {
		return req
	}
	extra, err := core.MergeUnknownJSONFields(req.ExtraFields, map[string]json.RawMessage{
		reasoningSplitKey: json.RawMessage(`true`),
	})
	if err != nil {
		return req
	}
	adapted := *req
	adapted.ExtraFields = extra
	return &adapted
}
