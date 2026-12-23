package entrim

import (
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// adaptChatRequest maps GoModel's nested reasoning shape onto Entrim's flat
// reasoning_effort member and clamps the effort to the low, medium, and high
// levels Entrim documents. Responses requests reach Entrim through chat
// translation, so this hook covers both surfaces.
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
// Entrim accepts. "none" and "minimal" use the lowest available level because
// Entrim does not document disabling reasoning, and "xhigh" and "max" use the
// highest documented level. Unknown values pass through for the upstream to
// judge.
func normalizeReasoningEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case "none", "minimal":
		return "low"
	case "xhigh", "max":
		return "high"
	default:
		return normalized
	}
}
