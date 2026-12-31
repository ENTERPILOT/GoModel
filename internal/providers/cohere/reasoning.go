package cohere

import (
	"context"
	"strconv"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// thinkingAnswerRoom is what a thinking budget leaves of max_tokens for the
// answer. Cohere refuses a budget above max_tokens and recommends leaving at
// least 1K tokens for the response.
const thinkingAnswerRoom = 1024

func thinkingForEffortWithContext(ctx context.Context, model, effort string, maxTokens *int) json.RawMessage {
	traits := core.ResolveModelTraits(ctx, "cohere", model)
	normalized := strings.ToLower(strings.TrimSpace(effort))
	if normalized == "none" {
		if traits.ThinkingMode != core.ThinkingAlwaysOn {
			return json.RawMessage(`{"type":"disabled"}`)
		}
		normalized = traits.AcceptedEfforts.LowestPositive()
	}
	budget := 0
	switch normalized {
	case "minimal", "low":
		budget = 1024
	case "medium":
		budget = 8192
	case "high", "xhigh":
		budget = 24576
	default:
		return nil
	}
	if traits.ThinkingMode == core.ThinkingUnsupported {
		return nil
	}
	if maxTokens != nil {
		if budget = min(budget, *maxTokens-thinkingAnswerRoom); budget < 1 {
			return json.RawMessage(`{"type":"disabled"}`)
		}
	}
	return json.RawMessage(`{"type":"enabled","token_budget":` + strconv.Itoa(budget) + `}`)
}
