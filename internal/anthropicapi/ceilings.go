package anthropicapi

import (
	"strings"

	"github.com/enterpilot/gomodel/internal/requestparams"
)

// The smallest budget_tokens Anthropic accepts, and the room for the answer
// kept next to a budget that has to fit under max_tokens. Both mirror the
// anthropic provider, which fits a translated request the same way.
const (
	minThinkingBudget  = 1024
	thinkingAnswerRoom = 1024
)

// adaptiveEffort is the level thinkingToReasoning gives adaptive thinking
// that names no effort.
const adaptiveEffort = "medium"

// defaultEffort is the level Anthropic itself runs adaptive thinking at when
// the request names none, which is what a forwarded body gets.
const defaultEffort = "high"

// WithinCeilings returns req lowered to its caller's ceilings, and whether
// that changed it: max_tokens above the token ceiling becomes the ceiling,
// output_config.effort above the effort ceiling becomes the ceiling, and
// adaptive thinking that names no effort, which Anthropic runs at
// defaultEffort, gets the ceiling when that is lower. A thinking budget is
// lowered to the budget the gateway sends for the ceiling level, then to
// what fits under a lowered max_tokens; adaptive thinking has no budget and
// is bounded by max_tokens itself. Thinking is turned off when the ceiling
// allows none or no valid budget fits. alwaysThinks marks a model that cannot
// stop thinking: where the ceiling allows none it gets adaptive thinking at
// "low", the least it accepts, as the anthropic provider asks it for effort
// "none". Only MaxTokens, Thinking and OutputConfig differ in the result,
// which is req itself when nothing does. A zero ceiling bounds nothing.
//
// It is for a request forwarded to Anthropic in its own dialect; one the
// translated pipeline serves is lowered there.
// NativeCeilingOptions describes the target model's thinking contract for
// native Anthropic Messages ceiling enforcement.
type NativeCeilingOptions struct {
	AlwaysThinks      bool
	DefaultThinks     bool
	CapDefault        bool
	UseBudgetStyle    bool
	DefaultEffort     string
	MinPositiveEffort string
}

func WithinCeilings(req *MessagesRequest, effortCeiling string, tokenCeiling int, alwaysThinks bool) (*MessagesRequest, bool) {
	return WithinCeilingsForModel(req, effortCeiling, tokenCeiling, NativeCeilingOptions{AlwaysThinks: alwaysThinks})
}

// WithinCeilingsWithOptions behaves like WithinCeilings, and when capDefault
// is true also constrains omitted thinking/effort on models that think by
// default (alwaysThinks or defaultThinks).
func WithinCeilingsWithOptions(req *MessagesRequest, effortCeiling string, tokenCeiling int, alwaysThinks, defaultThinks, capDefault bool) (*MessagesRequest, bool) {
	return WithinCeilingsForModel(req, effortCeiling, tokenCeiling, NativeCeilingOptions{
		AlwaysThinks:  alwaysThinks,
		DefaultThinks: defaultThinks,
		CapDefault:    capDefault,
	})
}

// WithinCeilingsForModel lowers req to effortCeiling and tokenCeiling using
// the target model's thinking options.
func WithinCeilingsForModel(req *MessagesRequest, effortCeiling string, tokenCeiling int, opts NativeCeilingOptions) (*MessagesRequest, bool) {
	if req == nil {
		return req, false
	}
	maxTokens, thinking, effort := req.MaxTokens, req.Thinking, ""
	if req.OutputConfig != nil {
		effort = req.OutputConfig.Effort
	}
	if tokenCeiling > 0 && maxTokens > tokenCeiling {
		maxTokens = tokenCeiling
	}
	if strings.TrimSpace(effortCeiling) != "" {
		thinking, effort = effortWithinCeiling(thinking, effort, effortCeiling, opts)
	}
	if (maxTokens < req.MaxTokens || req.Thinking == nil) && maxTokens > 0 && thinking != nil && thinking.Type == "enabled" && thinking.BudgetTokens >= maxTokens {
		budget := max(maxTokens-thinkingAnswerRoom, minThinkingBudget)
		if budget >= maxTokens {
			thinking = &Thinking{Type: "disabled"}
		} else {
			thinking = &Thinking{Type: "enabled", BudgetTokens: budget}
		}
	}

	lowered := *req
	changed := maxTokens != req.MaxTokens
	lowered.MaxTokens = maxTokens
	if thinking != req.Thinking {
		lowered.Thinking, changed = thinking, true
	}
	if effort != "" && (req.OutputConfig == nil || effort != req.OutputConfig.Effort) {
		config := OutputConfig{Effort: effort}
		if req.OutputConfig != nil {
			config.Format = req.OutputConfig.Format
		}
		lowered.OutputConfig, changed = &config, true
	}
	if !changed {
		return req, false
	}
	return &lowered, true
}

// effortWithinCeiling lowers a thinking config and an output_config effort
// to ceiling. thinking is returned as it is, or replaced, never edited.
func effortWithinCeiling(thinking *Thinking, effort, ceiling string, opts NativeCeilingOptions) (*Thinking, string) {
	defEffort := strings.ToLower(strings.TrimSpace(opts.DefaultEffort))
	if defEffort == "" {
		defEffort = defaultEffort
	}
	minEffort := strings.ToLower(strings.TrimSpace(opts.MinPositiveEffort))
	if minEffort == "" {
		minEffort = "low"
	}
	targetEffort := messagesEffortFor(ceiling, minEffort)
	limit := requestparams.EffortRank(ceiling)
	exceeds := func(level string) bool {
		rank := requestparams.EffortRank(level)
		return rank < 0 || rank > limit
	}
	budget := effortBudget(ceiling)
	thinks := thinking != nil && thinking.Type != "" && thinking.Type != "disabled"
	if opts.CapDefault && (opts.AlwaysThinks || opts.DefaultThinks) && thinking == nil {
		if budget == 0 {
			if !opts.AlwaysThinks {
				if strings.TrimSpace(effort) != "" && exceeds(effort) {
					effort = targetEffort
				}
				return &Thinking{Type: "disabled"}, effort
			}
			if opts.UseBudgetStyle {
				return &Thinking{Type: "enabled", BudgetTokens: minThinkingBudget}, ""
			}
			return &Thinking{Type: "adaptive"}, targetEffort
		}
		if strings.TrimSpace(effort) == "" && exceeds(defEffort) {
			if opts.UseBudgetStyle {
				return &Thinking{Type: "enabled", BudgetTokens: budget}, ""
			}
			return &Thinking{Type: "adaptive"}, targetEffort
		}
	}
	switch {
	case !thinks || budget > 0:
	case !opts.AlwaysThinks:
		thinking, thinks = &Thinking{Type: "disabled"}, false
	case thinking.Type != "adaptive":
		thinking = &Thinking{Type: "adaptive"}
	}
	switch {
	case strings.TrimSpace(effort) != "":
		if exceeds(effort) {
			effort = targetEffort
		}
	case thinks && thinking.Type == "adaptive" && exceeds(defEffort):
		effort = targetEffort
	}
	if thinks && thinking.Type == "enabled" && thinking.BudgetTokens > budget {
		thinking = &Thinking{Type: "enabled", BudgetTokens: budget}
	}
	return thinking, effort
}

func messagesEffortFor(ceiling, minEffort string) string {
	level := strings.ToLower(strings.TrimSpace(ceiling))
	if minRank := requestparams.EffortRank(minEffort); minRank >= 1 {
		if cRank := requestparams.EffortRank(level); cRank >= 0 && cRank < minRank {
			return minEffort
		}
		return level
	}
	return messagesEffort(ceiling)
}

// EffortWithinCeiling returns the output_config.effort a body may carry for
// effort under ceiling: effort itself when it is a level within the ceiling,
// the ceiling's own level otherwise.
func EffortWithinCeiling(effort, ceiling string) string {
	if rank := requestparams.EffortRank(effort); rank >= 0 && rank <= requestparams.EffortRank(ceiling) {
		return effort
	}
	return messagesEffort(ceiling)
}

// messagesEffort is the output_config.effort that stands for a ceiling
// level. Anthropic's scale starts at "low", so the levels below it map there.
func messagesEffort(ceiling string) string {
	switch level := strings.ToLower(strings.TrimSpace(ceiling)); level {
	case "none", "minimal":
		return "low"
	default:
		return level
	}
}

// effortBudget is the budget_tokens the anthropic provider sends for effort;
// a level that allows no thinking allows no budget. thinkingToReasoning ranks
// a budget only coarsely, so a budget is held to this one instead: a client
// under a "high" ceiling cannot forward budget_tokens far above the gateway's
// own "high". The provider's tests hold this table and thinkingToReasoning's
// thresholds to its own.
func effortBudget(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "minimal", "low":
		return 5000
	case "medium":
		return 10000
	case "high", "xhigh", "max":
		return 20000
	default:
		return 0
	}
}
