package commandcode

import (
	"context"
	"os"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

// defaultReasoningEffortEnvVar names the override for the reasoning effort
// injected when a client sends no reasoning parameter at all.
const defaultReasoningEffortEnvVar = "COMMANDCODE_DEFAULT_REASONING_EFFORT"

// defaultReasoningEffort is injected when the client omits reasoning.
// Command Code's openai-shape models reject a bare request less often than
// OpenCode Zen's, but "reasoning_effort: none" is refused outright (400
// "Invalid option: expected one of off|low|medium|high|xhigh|max"), so an
// absent parameter must not read as "off" either: "low" is the cheapest
// level those models accept; raise it with
// COMMANDCODE_DEFAULT_REASONING_EFFORT. Models that ignore the parameter
// are unaffected.
const defaultReasoningEffort = "low"

// adaptChatRequest returns the AdaptChatRequest hook for Command Code's
// /chat/completions dialect. It maps GoModel's nested reasoning shape onto
// the top-level "reasoning_effort" string the upstream documents, and
// fills in defaultEffort when the client asked for no reasoning at all.
// An empty defaultEffort disables injection.
func adaptChatRequest(defaultEffort string) func(*core.ChatRequest) (*core.ChatRequest, error) {
	return func(req *core.ChatRequest) (*core.ChatRequest, error) {
		if req == nil {
			return req, nil
		}
		// GoModel's nested reasoning.effort is the canonical field: as
		// with every other provider using AdaptReasoningEffortRequest, it
		// wins over a flat reasoning_effort the client sent alongside it.
		if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
			return providers.AdaptReasoningEffortRequest(req, normalizeReasoningEffort(req.Reasoning.Effort))
		}
		// Nothing canonical to map: a client that speaks the flat wire
		// shape asked for reasoning too, so the default must not overwrite
		// it — but the flat value still goes through the same mapping:
		// "none"/"minimal" are refused upstream verbatim (400 Invalid
		// option), so the adapter normalizes them exactly like the nested
		// shape instead of forwarding them untouched. The normalization
		// runs regardless of the default-injection setting: disabling the
		// default must not resurrect the upstream 400 on a flat "none".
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
		// Only the default injection itself is gated by defaultEffort.
		if defaultEffort == "" {
			return req, nil
		}
		return providers.AdaptReasoningEffortRequest(req, defaultEffort)
	}
}

// normalizeReasoningEffort maps GoModel's effort levels onto the
// off/low/medium/high/xhigh/max set Command Code's openai shape accepts.
// Measured live 2026-12-18: "none" and "minimal" are refused (400 Invalid
// option), "off" is refused per-model on glm/ember (400 unsupported_value)
// but accepted on deepseek, and "low" is accepted everywhere. "none" and
// "minimal" therefore become "low" — the nearest level every model
// accepts — while "off" passes through for the upstream to judge (deepseek
// accepts it; the others answer their own 400, which the gateway retries
// without the field). Values outside GoModel's vocabulary pass through.
func normalizeReasoningEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case "none", "minimal":
		return "low"
	case "medium":
		return "medium"
	case "xhigh":
		return "xhigh"
	default:
		return normalized
	}
}

// effortLevels are the levels Command Code's openai shape accepts, in
// ascending order (the documented enum).
var effortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// withinEffortCeiling keeps the effort this adapter sends within the
// effort ceiling of the caller's policy. The gateway lowers the client's
// effort, but the adapter then injects defaultEffort into a request that
// set none and rounds levels it does not know. When that would exceed the
// ceiling, the request gets the highest accepted level at or below it;
// "low" when the ceiling is below every level, since the models that need
// the parameter cannot think less.
func withinEffortCeiling(ctx context.Context, req *core.ChatRequest, defaultEffort string) *core.ChatRequest {
	ceiling := core.RequestCeilingsFromContext(ctx).ReasoningEffort
	if req == nil || ceiling == "" {
		return req
	}
	sent := upstreamEffort(req, defaultEffort)
	limit := requestparams.EffortRank(ceiling)
	// upstreamEffort already normalizes the nested and flat shapes
	// ("none"→"low"), so a within-ceiling normalized effort needs no
	// clamp; only a genuinely over-ceiling effort is rewritten below.
	// Values the common scale does not know ("off", unknown levels) are
	// pass-through by design — like the nested branch — and are never
	// rewritten upward: EffortRank returns -1 for them, which must not
	// be read as "over the ceiling".
	if sent == "" {
		return req
	}
	rank := requestparams.EffortRank(sent)
	if rank < 0 || rank <= limit {
		return req
	}
	within := effortLevels[0]
	for _, level := range effortLevels {
		if requestparams.EffortRank(level) <= limit {
			within = level
		}
	}
	adapted := *req
	if req.Reasoning != nil {
		reasoning := *req.Reasoning
		reasoning.Effort = within
		adapted.Reasoning = &reasoning
	} else {
		adapted.Reasoning = &core.Reasoning{Effort: within}
	}
	adapted.ExtraFields = req.ExtraFields.Without("reasoning_effort")
	return &adapted
}

// upstreamEffort is the effort adaptChatRequest sends for req, or "" when
// it sends none.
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

// loadDefaultReasoningEffort resolves the effort injected for requests
// without reasoning, honoring COMMANDCODE_DEFAULT_REASONING_EFFORT.
// "none" and "off" disable injection for operators whose upstream models
// reject the parameter.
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
