package opencodego

import (
	"context"
	"os"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

// defaultReasoningEffortEnvVar names the no-reasoning injection override.
const defaultReasoningEffortEnvVar = "OPENCODE_GO_DEFAULT_REASONING_EFFORT"

// defaultReasoningEffort is injected when reasoning is omitted, because
// always-think models reject an absent parameter; raise via env override.
const defaultReasoningEffort = "low"

// adaptChatRequest maps nested reasoning onto flat reasoning_effort and
// injects defaultEffort when no reasoning was sent (empty disables).
func adaptChatRequest(defaultEffort string) func(*core.ChatRequest) (*core.ChatRequest, error) {
	return func(req *core.ChatRequest) (*core.ChatRequest, error) {
		if req == nil {
			return req, nil
		}
		// Nested reasoning.effort is canonical and wins over flat.
		if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
			return providers.AdaptReasoningEffortRequest(req, normalizeReasoningEffort(req.Reasoning.Effort))
		}
		// Flat reasoning still maps once; disabling injection must not
		// resurrect the nested/flat split.
		if raw := req.ExtraFields.Lookup("reasoning_effort"); raw != nil {
			var flat string
			if json.Unmarshal(raw, &flat) != nil {
				return req, nil
			}
			normalized := normalizeReasoningEffort(flat)
			if normalized == flat {
				return req, nil
			}
			return providers.AdaptReasoningEffortRequest(req, normalized)
		}
		if defaultEffort == "" {
			return req, nil
		}
		return providers.AdaptReasoningEffortRequest(req, defaultEffort)
	}
}

// normalizeReasoningEffort passes levels through except minimal -> low,
// because upstream has no word for it; none stays none.
func normalizeReasoningEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case "minimal":
		return "low"
	default:
		return normalized
	}
}

const adapterEffortFloor = "low"

// effortLevels are accepted upstream levels in gateway effort order.
var effortLevels = []string{"none", "low", "medium", "high", "xhigh", "max"}

// withinEffortCeiling clamps the sent effort to the policy ceiling.
func withinEffortCeiling(ctx context.Context, req *core.ChatRequest, defaultEffort string) *core.ChatRequest {
	ceiling := core.RequestCeilingsFromContext(ctx).ReasoningEffort
	if req == nil || ceiling == "" {
		return req
	}
	sent := upstreamEffort(req, defaultEffort)
	limit := requestparams.EffortRank(ceiling)
	if limit < 0 {
		return req
	}
	if sent == "" {
		return req
	}
	rank := requestparams.EffortRank(sent)
	if rank >= 0 && rank <= limit {
		// An explicit none within a none ceiling still floors for
		// always-think models; every other within-ceiling request is kept.
		if sent == "none" && limit == 0 && anthropic.AlwaysThinks(bareModelID(req.Model)) {
			return chatRequestWithEffort(req, adapterEffortFloor)
		}
		return req
	}
	within := effortLevels[0]
	for _, level := range effortLevels {
		if requestparams.EffortRank(level) <= limit {
			within = level
		}
	}
	// A clamped none cannot stop an always-think model; the floor is
	// then the lowest accepted level.
	if anthropic.AlwaysThinks(bareModelID(req.Model)) && within == "none" {
		within = adapterEffortFloor
	}
	return chatRequestWithEffort(req, within)
}

func chatRequestWithEffort(req *core.ChatRequest, effort string) *core.ChatRequest {
	adapted := *req
	if req.Reasoning != nil {
		reasoning := *req.Reasoning
		reasoning.Effort = effort
		adapted.Reasoning = &reasoning
	} else {
		adapted.Reasoning = &core.Reasoning{Effort: effort}
	}
	adapted.ExtraFields = req.ExtraFields.Without("reasoning_effort")
	return &adapted
}

// upstreamEffort ranks the raw effort adaptChatRequest will send.
func upstreamEffort(req *core.ChatRequest, defaultEffort string) string {
	if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
		return normalizeReasoningEffort(req.Reasoning.Effort)
	}
	if raw := req.ExtraFields.Lookup("reasoning_effort"); raw != nil {
		var flat string
		if json.Unmarshal(raw, &flat) != nil {
			return "?"
		}
		return normalizeReasoningEffort(flat)
	}
	return defaultEffort
}

// loadDefaultReasoningEffort resolves the injection override; none/off disable.
func loadDefaultReasoningEffort() string {
	override := strings.TrimSpace(os.Getenv(defaultReasoningEffortEnvVar))
	if override == "" {
		return defaultReasoningEffort
	}
	if strings.EqualFold(override, "none") || strings.EqualFold(override, "off") {
		return ""
	}
	return normalizeReasoningEffort(override)
}
