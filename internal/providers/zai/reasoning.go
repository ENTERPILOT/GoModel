package zai

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// adaptChatRequestWithContext rewrites GoModel's common reasoning shape (and
// flat reasoning_effort) into Z.ai's top-level reasoning_effort string, clamped
// via the target model's ModelRuntimeTraits (from models.json, with centralized
// fallback).
func adaptChatRequestWithContext(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	adapted, _, err := providers.AdaptChatEffortFromTraits(ctx, req, "zai")
	return adapted, err
}

func normalizeReasoningEffort(model, effort string) string {
	mapped, keep := core.CompileModelRuntimeTraits("zai", model, nil).ClampEffort(effort)
	if !keep {
		return ""
	}
	return mapped
}
