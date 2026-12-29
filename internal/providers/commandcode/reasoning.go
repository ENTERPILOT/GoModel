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
// are unaffected. (An explicit client "none" is the caller's own choice
// and maps to "off" — see normalizeReasoningEffort — but silence here
// must not become "off" that half the fleet refuses.)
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
		// Anthropic replay is foreign on this OpenAI-shaped route and
		// must not reach upstream, whatever the router preserved.
		// Strip it here, on a copy, before any branch below can return
		// the caller's request untouched. (Defense in depth: the
		// router already drops non-owned vendors for this type.)
		req = withoutAnthropicReplay(req)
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

// withoutAnthropicReplay returns req without any anthropic extra_content
// replay state, on a copy; req itself when it carries none. It mirrors the
// router's per-message stripping for the vendor this provider otherwise
// owns, scoped to the chat route where that vendor is foreign.
func withoutAnthropicReplay(req *core.ChatRequest) *core.ChatRequest {
	// HasForeignExtraContent/WithoutForeignExtraContent take the vendor
	// to KEEP, so "" removes every vendor, anthropic included.
	const vendor = ""
	hasReplay := false
	for _, message := range req.Messages {
		if message.ExtraFields.HasForeignExtraContent(vendor) {
			hasReplay = true
			break
		}
		for _, call := range message.ToolCalls {
			if call.ExtraFields.HasForeignExtraContent(vendor) || call.Function.ExtraFields.HasForeignExtraContent(vendor) {
				hasReplay = true
				break
			}
		}
		if hasReplay {
			break
		}
	}
	if !hasReplay {
		return req
	}
	adapted := *req
	adapted.Messages = make([]core.Message, len(req.Messages))
	for i, message := range req.Messages {
		message.ExtraFields = message.ExtraFields.WithoutForeignExtraContent(vendor)
		if message.ToolCalls != nil {
			message.ToolCalls = append([]core.ToolCall(nil), message.ToolCalls...)
			for j := range message.ToolCalls {
				call := &message.ToolCalls[j]
				call.ExtraFields = call.ExtraFields.WithoutForeignExtraContent(vendor)
				call.Function.ExtraFields = call.Function.ExtraFields.WithoutForeignExtraContent(vendor)
			}
		}
		adapted.Messages[i] = message
	}
	return &adapted
}

// normalizeReasoningEffort maps GoModel's effort levels onto the
// off/low/medium/high/xhigh/max set Command Code's openai shape accepts.
// Measured live 2026-12-18: "none" and "minimal" are refused everywhere on
// the openai shape (400 Invalid option: expected one of
// "off"|"low"|"medium"|"high"|"xhigh"|"max"), and "off" is refused
// per-model on glm/ember/kimi (400 unsupported_value, "does not support
// reasoning_effort "off") but accepted on deepseek/hy4/mimo (no reasoning
// tokens reported; on hy4/mimo measured 0); "low" is accepted everywhere.
// GoModel's "none" — its own lowest level, "thinking off" — therefore
// maps to the upstream's own "off": models that can think off switch off,
// the others answer their own 400, which a virtual model's failover
// sweeps to the next leg (the gateway matches the error code + message,
// no field-stripping retry).
// "minimal" has no upstream word for "almost off", so it stays at "low",
// the level every model accepts. Values outside GoModel's vocabulary pass
// through.
func normalizeReasoningEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case "none":
		return "off"
	case "minimal":
		return "low"
	case "medium":
		return "medium"
	case "xhigh":
		return "xhigh"
	default:
		return normalized
	}
}

// effortLevels are the levels the ceiling clamp may send, in ascending
// order. Neither "none" nor "off" belongs here: Command Code refuses
// "none" verbatim, and "off" only some models accept (400
// unsupported_value on glm/ember/kimi, measured 2026-12-29), so the
// clamp must never invent either — only an explicit client "none"
// maps to "off" through normalizeReasoningEffort.
var effortLevels = []string{"low", "medium", "high", "xhigh", "max"}

const adapterEffortFloor = "low"

// withinEffortCeiling keeps the effort this adapter sends within the
// effort ceiling of the caller's policy. The gateway lowers the client's
// effort, but the adapter then injects defaultEffort into a request that
// set none and rounds levels it does not know. When that would exceed the
// ceiling, the request gets the highest accepted level at or below it;
// "low" when the ceiling is below every level, and always under a
// "none" ceiling (adapterEffortFloor), since the clamp may not invent
// "off" (see effortLevels). Explicit client "off" passes through.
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
	// A "none" ceiling always floors to "low": a gateway-set "none" is
	// indistinguishable from a client's own within-ceiling "none", and
	// "off" may not go upstream here because half the fleet refuses it
	// (400 unsupported_value). An explicit client "off" keeps its own
	// meaning and is not floored.
	if strings.EqualFold(strings.TrimSpace(ceiling), "none") {
		if sent == "off" && rawIsExplicitOff(req) {
			return req
		}
		return chatRequestWithEffort(req, adapterEffortFloor)
	}
	// upstreamEffort already normalizes the nested and flat shapes
	// ("none"→"off"), so a within-ceiling normalized effort needs no
	// clamp; only a genuinely over-ceiling effort is rewritten below.
	// Values the common scale does not know ("off", unknown levels) are
	// pass-through by design — like the nested branch — and are never
	// rewritten upward: EffortRank returns -1 for them, which must not
	// be read as "over the ceiling".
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
	return chatRequestWithEffort(req, within)
}

// chatRequestWithEffort returns a copy of req with effort set in the
// nested reasoning object (other fields preserved) and the flat field
// stripped, so the adapter sends exactly this level.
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

// rawIsExplicitOff reports whether the caller sent "off" verbatim
// (nested wins, then flat), before normalization.
func rawIsExplicitOff(req *core.ChatRequest) bool {
	if req.Reasoning != nil && strings.TrimSpace(req.Reasoning.Effort) != "" {
		return strings.EqualFold(strings.TrimSpace(req.Reasoning.Effort), "off")
	}
	if raw := req.ExtraFields.Lookup("reasoning_effort"); raw != nil {
		var flat string
		if json.Unmarshal(raw, &flat) == nil {
			return strings.EqualFold(strings.TrimSpace(flat), "off")
		}
	}
	return false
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
