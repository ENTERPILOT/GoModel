package opencodego

import (
	"context"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

// The effort this adapter injects or rounds to stays within the caller's
// effort ceiling.
func TestWithinEffortCeiling(t *testing.T) {
	tests := []struct {
		name          string
		model         string
		reasoning     *core.Reasoning
		flat          string
		defaultEffort string
		ceiling       string
		// want is the effort sent upstream; "" means the request is kept.
		want string
	}{
		{name: "no ceiling keeps the default", defaultEffort: "max"},
		{name: "unknown ceiling keeps the request", reasoning: &core.Reasoning{Effort: "max"}, ceiling: "future-level"},
		{name: "a default above the ceiling is lowered", defaultEffort: "max", ceiling: "high", want: "high"},
		{name: "a default within the ceiling is kept", defaultEffort: "low", ceiling: "medium"},
		{name: "a ceiling below every level sends the lowest", defaultEffort: "high", ceiling: "none", want: "none"},
		{name: "no injection, nothing to bound", ceiling: "low"},
		{name: "an explicit none under a high ceiling stays none", reasoning: &core.Reasoning{Effort: "none"}, defaultEffort: "low", ceiling: "high"},
		{name: "an explicit none under a max ceiling stays none", reasoning: &core.Reasoning{Effort: "none"}, defaultEffort: "low", ceiling: "max"},
		// An explicit none under a none ceiling falls through the rank
		// clamp below and returns the request untouched.
		{name: "an explicit none under a none ceiling stays none", reasoning: &core.Reasoning{Effort: "none"}, defaultEffort: "low", ceiling: "none"},
		{name: "an absent none under a none ceiling clamps the default to none", defaultEffort: "high", ceiling: "none", want: "none"},
		{name: "a flat none under a high ceiling stays none", flat: `"none"`, defaultEffort: "low", ceiling: "high"},
		// A flat none under a none ceiling also falls through the rank
		// clamp untouched, like the nested case above.
		{name: "a flat uppercase none under a none ceiling stays none", flat: `"NONE"`, defaultEffort: "low", ceiling: "none"},
		{name: "a flat none under a none ceiling stays none", flat: `"none"`, defaultEffort: "low", ceiling: "none"},
		{name: "an xhigh within its own ceiling is kept", reasoning: &core.Reasoning{Effort: "xhigh"}, defaultEffort: "low", ceiling: "xhigh"},
		{name: "an xhigh above a high ceiling is lowered to high", reasoning: &core.Reasoning{Effort: "xhigh"}, defaultEffort: "low", ceiling: "high", want: "high"},
		{name: "a medium within its own ceiling is kept", reasoning: &core.Reasoning{Effort: "medium"}, defaultEffort: "low", ceiling: "medium"},
		{name: "a medium above a low ceiling is lowered to low", reasoning: &core.Reasoning{Effort: "medium"}, defaultEffort: "low", ceiling: "low", want: "low"},
		{name: "an xhigh within a max ceiling is kept as xhigh", reasoning: &core.Reasoning{Effort: "xhigh"}, defaultEffort: "low", ceiling: "max"},
		{name: "a max above an xhigh ceiling is lowered to xhigh", reasoning: &core.Reasoning{Effort: "max"}, defaultEffort: "low", ceiling: "xhigh", want: "xhigh"},
		{name: "a high above a medium ceiling is lowered to medium", reasoning: &core.Reasoning{Effort: "high"}, defaultEffort: "low", ceiling: "medium", want: "medium"},
		{name: "a flat minimal under a low ceiling stays minimal at this layer (kept)", flat: `"minimal"`, defaultEffort: "low", ceiling: "low"},
		{name: "an unknown effort above a high ceiling is lowered to high", reasoning: &core.Reasoning{Effort: "turbo"}, defaultEffort: "low", ceiling: "high", want: "high"},
		{name: "a flat effort above the ceiling is replaced", flat: `"max"`, defaultEffort: "low", ceiling: "high", want: "high"},
		// A clamped none cannot stop an always-think model; the floor
		// (low) also applies under a minimal ceiling, not only under
		// a none ceiling.
		{name: "an always-thinking model above a minimal ceiling floors to low", model: "claude-fable-5", reasoning: &core.Reasoning{Effort: "max"}, defaultEffort: "low", ceiling: "minimal", want: "low"},
		{name: "an always-thinking model above a none ceiling floors to low", model: "claude-fable-5", reasoning: &core.Reasoning{Effort: "max"}, defaultEffort: "low", ceiling: "none", want: "low"},
		{name: "an always-thinking model with explicit none under a none ceiling floors to low", model: "claude-fable-5", reasoning: &core.Reasoning{Effort: "none"}, defaultEffort: "low", ceiling: "none", want: "low"},
		{name: "a prefixed always-thinking model above a minimal ceiling floors to low", model: "opencode_go/claude-fable-5", reasoning: &core.Reasoning{Effort: "max"}, defaultEffort: "low", ceiling: "minimal", want: "low"},
		{name: "a prefixed always-thinking model with explicit none under a none ceiling floors to low", model: "opencode_go/claude-fable-5", reasoning: &core.Reasoning{Effort: "none"}, defaultEffort: "low", ceiling: "none", want: "low"},
		{name: "a regular model above a minimal ceiling clamps to none", model: "kimi-k2-thinking", reasoning: &core.Reasoning{Effort: "max"}, defaultEffort: "low", ceiling: "minimal", want: "none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := tt.model
			if model == "" {
				model = "kimi-k2-thinking"
			}
			req := &core.ChatRequest{Model: model, Reasoning: tt.reasoning}
			if tt.flat != "" {
				req.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning_effort": json.RawMessage(tt.flat)})
			}
			ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: tt.ceiling})

			got := withinEffortCeiling(ctx, req, tt.defaultEffort)

			if tt.want == "" {
				assert.Same(t, req, got)
				return
			}
			require.NotNil(t, got.Reasoning)
			assert.Equal(t, tt.want, got.Reasoning.Effort)
			assert.Nil(t, got.ExtraFields.Lookup("reasoning_effort"))
		})
	}
}
