package opencodego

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
const defaultReasoningEffortEnvVar = "OPENCODE_GO_DEFAULT_REASONING_EFFORT"

// defaultReasoningEffort is injected when the client omits reasoning. Some
// OpenCode Zen models always think and reject a request that leaves the
// parameter out ("This model always engages in thinking and cannot be
// disabled; please use low, high, or max"), so an absent parameter must not
// read as "thinking off". "low" is the cheapest level those models accept;
// raise it with OPENCODE_GO_DEFAULT_REASONING_EFFORT. Models that ignore the
// parameter are unaffected.
const defaultReasoningEffort = "low"

// adaptChatRequest returns the AdaptChatRequest hook for OpenCode Zen's
// /chat/completions dialect. It maps GoModel's nested reasoning shape onto the
// top-level "reasoning_effort" string the upstream documents, and fills in
// defaultEffort when the client asked for no reasoning at all. An empty
// defaultEffort disables injection.
func adaptChatRequest(defaultEffort string) func(*core.ChatRequest) (*core.ChatRequest, error) {
	return func(req *core.ChatRequest) (*core.ChatRequest, error) {
		if req == nil {
			return req, nil
		}
		// GoModel's nested reasoning.effort is the canonical field: as with
		// every other provider using AdaptReasoningEffortRequest, it wins over
		// a flat reasoning_effort the client sent alongside it.
		if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
			return providers.AdaptReasoningEffortRequest(req, normalizeReasoningEffort(req.Reasoning.Effort))
		}
		// Nothing canonical to map: a client that speaks the flat wire shape
		// asked for reasoning too, so the default must not overwrite it.
		if defaultEffort == "" || req.ExtraFields.Lookup("reasoning_effort") != nil {
			return req, nil
		}
		return providers.AdaptReasoningEffortRequest(req, defaultEffort)
	}
}

// adaptResponsesRequest applies to a native Responses request the policy
// adaptChatRequest applies to chat: the effort is mapped onto the low/high/max
// set OpenCode Zen accepts, and defaultEffort fills in one that carries none.
// The Responses dialect already speaks the nested reasoning object, so only the
// effort level and the injected default differ from what the client sent.
func adaptResponsesRequest(defaultEffort string) func(*core.ResponsesRequest) *core.ResponsesRequest {
	return func(req *core.ResponsesRequest) *core.ResponsesRequest {
		if req == nil {
			return nil
		}
		// A flat reasoning_effort is the chat dialect's shape, not a member the
		// Responses endpoint defines. The client clearly asked for reasoning, so
		// the value is promoted onto the nested object instead of being forwarded
		// unchanged: dropping it would let the default override the client's
		// choice, and keeping it would send an unknown field upstream.
		flatEffort, hadFlat := flatReasoningEffort(req.ExtraFields)
		if hadFlat {
			withoutFlat := *req
			withoutFlat.ExtraFields = req.ExtraFields.Without("reasoning_effort")
			req = &withoutFlat
		}
		// reasoning.effort stays canonical: it wins over the flat member, the
		// same precedence adaptChatRequest applies.
		effort := ""
		if req.Reasoning != nil {
			effort = strings.TrimSpace(req.Reasoning.Effort)
		}
		if effort == "" {
			effort = flatEffort
		}
		if effort == "" {
			if defaultEffort == "" {
				return req
			}
			effort = defaultEffort
		}
		effort = normalizeReasoningEffort(effort)
		if req.Reasoning != nil && effort == req.Reasoning.Effort {
			return req
		}
		reasoning := core.Reasoning{}
		if req.Reasoning != nil {
			reasoning = *req.Reasoning
		}
		reasoning.Effort = effort
		adapted := *req
		adapted.Reasoning = &reasoning
		return &adapted
	}
}

// flatReasoningEffort reports the value of a top-level reasoning_effort member
// and whether the client sent one at all. A value that is not a string yields an
// empty effort but still reports its presence, so the unsupported member is
// dropped rather than forwarded.
func flatReasoningEffort(fields core.UnknownJSONFields) (string, bool) {
	raw := fields.Lookup("reasoning_effort")
	if len(raw) == 0 {
		return "", false
	}
	var effort string
	if json.Unmarshal(raw, &effort) != nil {
		return "", true
	}
	return strings.TrimSpace(effort), true
}

// normalizeReasoningEffort maps GoModel's effort levels onto the low/high/max
// set OpenCode Zen accepts, downgrading the levels it does not know to their
// nearest supported equivalent. "none" becomes "low" because the models that
// enforce this cannot turn thinking off. Values outside GoModel's vocabulary
// pass through for the upstream to judge.
func normalizeReasoningEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case "none", "minimal", "low", "medium":
		return "low"
	case "xhigh", "max":
		return "max"
	default:
		return normalized
	}
}

// effortLevels are the levels OpenCode Zen accepts, in ascending order.
var effortLevels = []string{"low", "high", "max"}

// withinEffortCeiling keeps the effort this adapter sends within the effort
// ceiling of the caller's policy. The gateway lowers the client's effort, but
// the adapter then injects defaultEffort into a request that set none and
// rounds levels it does not know to its own (xhigh becomes max). When that
// would exceed the ceiling, the request gets the highest accepted level at or
// below it; "low" when the ceiling is below every level, since the models
// that need the parameter cannot think less.
func withinEffortCeiling(ctx context.Context, req *core.ChatRequest, defaultEffort string) *core.ChatRequest {
	if req == nil {
		return req
	}
	return boundChatEffort(ctx, req, upstreamEffort(req, defaultEffort))
}

// withinAdaptedChatEffortCeiling is withinEffortCeiling for a chat request the
// adapter already ran on. Bound before the adapter, the check sees a request
// that carries no effort and lets the injected default through untouched, so
// every route the adapter does not precede must bound the request afterwards.
// The adapter has already injected and normalized the effort then, which is why
// it needs no default of its own.
func withinAdaptedChatEffortCeiling(ctx context.Context, req *core.ChatRequest) *core.ChatRequest {
	if req == nil {
		return req
	}
	sent := normalizeReasoningEffort(upstreamEffort(req, ""))
	req = normalizeFlatChatEffort(req, sent)
	return boundChatEffort(ctx, req, sent)
}

// normalizeFlatChatEffort returns req with a flat reasoning_effort rewritten to
// effort. adaptChatRequest normalizes the nested effort it maps, but leaves a
// flat-only request untouched; this route forwards that member upstream, so the
// flat level must be normalized here or a "medium"/"xhigh" reaches OpenCode Zen
// raw, outside its low/high/max set. A request whose flat value already matches,
// or carries none, is returned unchanged.
func normalizeFlatChatEffort(req *core.ChatRequest, effort string) *core.ChatRequest {
	raw := req.ExtraFields.Lookup("reasoning_effort")
	if len(raw) == 0 {
		return req
	}
	var current string
	if json.Unmarshal(raw, &current) != nil || strings.TrimSpace(current) == effort {
		return req
	}
	encoded, err := json.Marshal(effort)
	if err != nil {
		return req
	}
	extra, err := core.MergeUnknownJSONFields(req.ExtraFields, map[string]json.RawMessage{"reasoning_effort": encoded})
	if err != nil {
		return req
	}
	adapted := *req
	adapted.ExtraFields = extra
	return &adapted
}

// boundChatEffort returns req with an effort above the caller's ceiling lowered,
// as the nested effort the chat adapter maps onto the wire member. A request
// already within the ceiling is returned unchanged.
func boundChatEffort(ctx context.Context, req *core.ChatRequest, sent string) *core.ChatRequest {
	if req == nil {
		return req
	}
	within, lowered := clampEffortToCeiling(ctx, sent)
	if !lowered {
		return req
	}
	reasoning := core.Reasoning{}
	if req.Reasoning != nil {
		reasoning = *req.Reasoning
	}
	reasoning.Effort = within
	adapted := *req
	adapted.Reasoning = &reasoning
	adapted.ExtraFields = req.ExtraFields.Without("reasoning_effort")
	return &adapted
}

// withinResponsesEffortCeiling keeps the effort a native Responses request sends
// within the caller's ceiling. It applies after adaptResponsesRequest, which is
// what fills in the default effort and normalizes the level, so the effort it
// bounds is the one that actually travels.
func withinResponsesEffortCeiling(ctx context.Context, req *core.ResponsesRequest) *core.ResponsesRequest {
	if req == nil {
		return req
	}
	effort := ""
	if req.Reasoning != nil {
		effort = strings.TrimSpace(req.Reasoning.Effort)
	}
	within, lowered := clampEffortToCeiling(ctx, effort)
	if !lowered {
		return req
	}
	reasoning := *req.Reasoning
	reasoning.Effort = within
	adapted := *req
	adapted.Reasoning = &reasoning
	return &adapted
}

// clampEffortToCeiling returns the level OpenCode Zen should be sent instead of
// effort to stay within the caller's ceiling, and whether it differs: the
// highest accepted level at or below the ceiling, or "low" when the ceiling is
// below every level. An empty effort, or no ceiling at all, leaves it untouched.
func clampEffortToCeiling(ctx context.Context, effort string) (string, bool) {
	ceiling := core.RequestCeilingsFromContext(ctx).ReasoningEffort
	if effort == "" || ceiling == "" {
		return effort, false
	}
	limit := requestparams.EffortRank(ceiling)
	if rank := requestparams.EffortRank(effort); rank >= 0 && rank <= limit {
		return effort, false
	}
	within := effortLevels[0]
	for _, level := range effortLevels {
		if requestparams.EffortRank(level) <= limit {
			within = level
		}
	}
	return within, true
}

// upstreamEffort is the effort adaptChatRequest sends for req, or "" when it
// sends none.
func upstreamEffort(req *core.ChatRequest, defaultEffort string) string {
	if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
		return normalizeReasoningEffort(req.Reasoning.Effort)
	}
	if raw := req.ExtraFields.Lookup("reasoning_effort"); raw != nil {
		var flat string
		if json.Unmarshal(raw, &flat) != nil {
			return "?"
		}
		return flat
	}
	return defaultEffort
}

// loadDefaultReasoningEffort resolves the effort injected for requests without
// reasoning, honoring OPENCODE_GO_DEFAULT_REASONING_EFFORT. "none" and "off"
// disable injection for operators whose upstream models reject the parameter.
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
