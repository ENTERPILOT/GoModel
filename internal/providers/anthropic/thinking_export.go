package anthropic

import (
	"context"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// Thinking is the thinking configuration of a Claude request, for the
// adapters that reach Claude through another vendor's API (Bedrock Converse)
// and so cannot reuse the Messages request translation. Type, BudgetTokens
// and Display are the members of the Messages "thinking" object; Effort is
// output_config.effort. Zero members are left out of the request.
type Thinking struct {
	Type         string
	BudgetTokens int
	Display      string
	Effort       string
}

// ThinkingFor returns the thinking configuration model takes for the
// reasoning effort and reasoning summary req asks for, by the rules the
// Messages translation applies. ok is false when the request should carry no
// thinking configuration. model is Anthropic's own model ID, which need not
// be req.Model.
func ThinkingFor(model string, req *core.ChatRequest) (Thinking, bool) {
	return ThinkingForWithContext(context.Background(), model, req)
}

// ThinkingForWithContext is ThinkingFor using precomputed ModelRuntimeTraits
// and request ceilings from ctx when present.
func ThinkingForWithContext(ctx context.Context, model string, req *core.ChatRequest) (Thinking, bool) {
	traits := core.ResolveModelTraits(ctx, "anthropic", model)
	return thinkingForTraits(ctx, traits, req)
}

func thinkingForTraits(ctx context.Context, traits core.ModelRuntimeTraits, req *core.ChatRequest) (Thinking, bool) {
	var (
		thinking *anthropicThinking
		effort   string
	)
	if requested := effectiveAnthropicEffort(ctx, req, traits); requested != "" {
		thinking, effort = reasoningThinkingWithTraits(traits, requested)
	}
	if wantsReasoningSummary(req) {
		summarized := &anthropicRequest{Thinking: thinking}
		applyReasoningSummaryWithTraits(summarized, traits)
		thinking = summarized.Thinking
	}
	if thinking == nil {
		return Thinking{}, false
	}
	return Thinking{
		Type:         thinking.Type,
		BudgetTokens: thinking.BudgetTokens,
		Display:      thinking.Display,
		Effort:       effort,
	}, true
}

func effectiveAnthropicEffort(ctx context.Context, req *core.ChatRequest, traits core.ModelRuntimeTraits) string {
	if explicit := resolveAnthropicReasoningEffort(req); explicit != "" {
		return explicit
	}
	return strings.ToLower(strings.TrimSpace(providers.EffectiveChatEffort(ctx, req, traits)))
}

// RejectsSamplingParameters reports whether model answers a request carrying
// temperature or top_p with an error, whatever the value.
func RejectsSamplingParameters(model string) bool {
	return RejectsSamplingParametersWithContext(context.Background(), model)
}

// RejectsSamplingParametersWithContext reports whether model rejects
// temperature and top_p, consulting precomputed ModelRuntimeTraits on ctx.
func RejectsSamplingParametersWithContext(ctx context.Context, model string) bool {
	return core.ResolveModelTraits(ctx, "anthropic", model).Sampling == core.SamplingNone
}

// Thinking budget values the Messages translation uses, for adapters that
// fit a budget under an output limit the same way.
const (
	// MinThinkingBudget is the smallest thinking budget_tokens Claude accepts.
	MinThinkingBudget = minThinkingBudget
	// ThinkingAnswerRoom is the room GoModel keeps for the answer when it
	// raises max_tokens above a thinking budget.
	ThinkingAnswerRoom = thinkingAnswerRoom
)
