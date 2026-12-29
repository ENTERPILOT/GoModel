package opencodego

import (
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/deepseek"
)

// chatRequestAdapter composes reasoning for all models, then DeepSeek
// requirements for DeepSeek models.
func chatRequestAdapter(defaultEffort string, jsonSchemaMode deepseek.JSONSchemaMode) func(*core.ChatRequest) (*core.ChatRequest, error) {
	adaptReasoning := adaptChatRequest(defaultEffort)
	return func(req *core.ChatRequest) (*core.ChatRequest, error) {
		adapted, err := adaptReasoning(req)
		if err != nil || adapted == nil || !deepseek.IsModel(adapted.Model) {
			return adapted, err
		}
		return deepseek.AdaptCompatibility(adapted, "opencode_go", jsonSchemaMode)
	}
}
