package entrim

import (
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// adaptChatRequest maps GoModel's nested reasoning shape onto Entrim's flat
// reasoning_effort member. Entrim accepts low, medium, and high, and none on
// models whose reasoning can be disabled, so minimal clamps to low and xhigh
// and max clamp to high while none passes through. Responses requests reach
// Entrim through chat translation, so this hook covers both surfaces.
func adaptChatRequest(req *core.ChatRequest) (*core.ChatRequest, error) {
	if req == nil {
		return req, nil
	}
	effort := providers.SentEffort(req)
	if effort == "" {
		if req.Reasoning != nil {
			return providers.DropReasoning(req), nil
		}
		return req, nil
	}
	return providers.AdaptReasoningEffortRequest(req, normalizeReasoningEffort(effort))
}

// normalizeReasoningEffort maps GoModel's effort vocabulary onto the levels
// Entrim accepts. "none" passes through because Entrim documents it as
// skipping reasoning on models that allow disabling it, "minimal" uses the
// lowest available level, and "xhigh" and "max" use the highest documented
// level. Unknown values pass through for the upstream to judge.
func normalizeReasoningEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case "minimal":
		return "low"
	case "xhigh", "max":
		return "high"
	default:
		return normalized
	}
}
