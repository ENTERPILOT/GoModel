package bedrockmantle

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

func requestRouter(mode string) func(context.Context, *llmclient.Request) {
	return func(ctx context.Context, req *llmclient.Request) {
		if req.Endpoint == "/models" {
			req.Endpoint = "/v1/models"
			return
		}
		prefix := "/v1"
		if mode == modeOpenAI || (mode == modeAuto && usesOpenAIPathWithContext(ctx, requestModel(req.Body))) {
			prefix = "/openai/v1"
		}
		req.Endpoint = prefix + req.Endpoint
	}
}

func requestModel(body any) string {
	switch req := body.(type) {
	case *core.ChatRequest:
		if req != nil {
			return req.Model
		}
	case *core.ResponsesRequest:
		if req != nil {
			return req.Model
		}
	}
	return ""
}

// usesOpenAIPath reports whether the model uses AWS Bedrock Mantle's /openai/v1
// route, driven by resolved ModelRuntimeTraits (endpoints in models.json, with
// centralized fallback for unlisted IDs).
func usesOpenAIPath(model string) bool {
	return usesOpenAIPathWithContext(context.Background(), model)
}

func usesOpenAIPathWithContext(ctx context.Context, model string) bool {
	return core.ResolveModelTraits(ctx, providerName, model).Has(core.TraitSupportsOpenAIMantlePath)
}
