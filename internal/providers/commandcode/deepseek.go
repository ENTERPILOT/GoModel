package commandcode

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/deepseek"
)

func chatRequestAdapter(defaultEffort string, jsonSchemaMode deepseek.JSONSchemaMode) func(context.Context, *core.ChatRequest) (*core.ChatRequest, error) {
	adaptReasoning := adaptChatRequest(defaultEffort)
	return func(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
		adapted, err := adaptReasoning(req)
		if err != nil || adapted == nil || !deepseek.IsModelWithContext(ctx, "commandcode", adapted.Model) {
			return adapted, err
		}
		return deepseek.AdaptCompatibilityWithContext(ctx, adapted, "commandcode", jsonSchemaMode)
	}
}
