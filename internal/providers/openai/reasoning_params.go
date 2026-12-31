package openai

import (
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// supportedEffort maps a reasoning effort onto the closest level the model
// accepts: a level below what it supports rounds up ("minimal" becomes "low"
// on GPT-5.1+), a level above rounds down ("max" becomes "xhigh"). Unknown
// efforts and models pass through.
func supportedEffort(model, effort string) string {
	return supportedEffortFromTraits(core.CompileModelRuntimeTraits("openai", model, nil), effort)
}

func supportedEffortFromTraits(traits core.ModelRuntimeTraits, effort string) string {
	if traits.AcceptedEfforts == 0 {
		return effort
	}
	mapped, keep := traits.ClampEffort(effort)
	if !keep {
		return effort
	}
	return mapped
}

func supportedEffortWithKeep(traits core.ModelRuntimeTraits, effort string) (string, bool) {
	trimmed := strings.TrimSpace(effort)
	if trimmed == "" || traits.ThinkingMode == core.ThinkingUnsupported {
		return "", false
	}
	if traits.ThinkingMode == core.ThinkingOnDemand &&
		(strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "off")) {
		return "", false
	}
	if traits.AcceptedEfforts == 0 {
		return trimmed, true
	}
	return traits.ClampEffort(trimmed)
}

// reasoningOff reports whether an effort turns reasoning off, the only case in
// which OpenAI reasoning models accept temperature and top_p.
func reasoningOff(effort string) bool {
	return effort == "none"
}

// flatEffort returns the reasoning_effort member of a request, or "".
func flatEffort(req *core.ChatRequest) string {
	var effort string
	if raw := req.ExtraFields.Lookup("reasoning_effort"); len(raw) > 0 && json.Unmarshal(raw, &effort) == nil {
		return strings.TrimSpace(effort)
	}
	return ""
}
