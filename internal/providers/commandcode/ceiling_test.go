package commandcode

import (
	"context"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestWithinEffortCeiling_PreservesReasoningFields(t *testing.T) {
	req := &core.ChatRequest{
		Model:     "z-ai/glm-5.3-flash",
		Reasoning: &core.Reasoning{Effort: "max", Summary: "detailed"},
	}
	ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "high"})

	got := withinEffortCeiling(ctx, req, "low")

	require.NotNil(t, got.Reasoning)
	assert.Equal(t, "high", got.Reasoning.Effort)
	assert.Equal(t, "detailed", got.Reasoning.Summary, "non-effort reasoning fields must survive the clamp")
	assert.Equal(t, "max", req.Reasoning.Effort, "the caller's request must not be mutated")
}

// The effort this adapter injects or bounds stays within the caller's
// effort ceiling.
func TestWithinEffortCeiling(t *testing.T) {
	tests := []struct {
		name          string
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
		{name: "a ceiling below every level sends the lowest", defaultEffort: "high", ceiling: "none", want: "low"},
		{name: "no injection, nothing to bound", ceiling: "low"},
		{name: "no injection under a none ceiling stays unsent", ceiling: "none"},
		{name: "a flat effort above the ceiling is replaced", flat: `"max"`, defaultEffort: "low", ceiling: "high", want: "high"},
		{name: "a flat none under a low ceiling stays off (client choice)", flat: `"none"`, defaultEffort: "max", ceiling: "low"},
		{name: "a floored none (ceiling none) keeps the floor, never off", reasoning: &core.Reasoning{Effort: "none"}, defaultEffort: "low", ceiling: "none", want: "low"},
		{name: "nested effort above the ceiling is lowered, summary kept", reasoning: &core.Reasoning{Effort: "max", Summary: "detailed"}, defaultEffort: "low", ceiling: "high", want: "high"},
		{name: "an explicit off is never rewritten upward", reasoning: &core.Reasoning{Effort: "off"}, defaultEffort: "low", ceiling: "max"},
		{name: "an unknown level is never rewritten upward", flat: `"turbo"`, defaultEffort: "low", ceiling: "max"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &core.ChatRequest{Model: "z-ai/glm-5.3-flash", Reasoning: tt.reasoning}
			if tt.flat != "" {
				req.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning_effort": json.RawMessage(tt.flat)})
			}
			ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: tt.ceiling})

			got := withinEffortCeiling(ctx, req, tt.defaultEffort)

			if tt.want == "" {
				require.Same(t, req, got)
				if req.Reasoning != nil {
					require.NotNil(t, got.Reasoning)
					assert.Equal(t, req.Reasoning.Effort, got.Reasoning.Effort)
				}
				return
			}
			// A clamped (over-ceiling) or floored request is rewritten:
			// the bounded effort lands in the nested Reasoning field
			// (preserving any other reasoning fields) and the flat field
			// is stripped. A within-ceiling request is kept untouched
			// (got == req, asserted above via want == ""); a floored
			// "none" under a "none" ceiling is rewritten to the floor.
			if got.Reasoning != nil {
				assert.Equal(t, tt.want, got.Reasoning.Effort)
			} else if raw := got.ExtraFields.Lookup("reasoning_effort"); raw != nil {
				assert.JSONEq(t, `"`+tt.want+`"`, string(raw))
			} else {
				t.Fatalf("clamped request carries no effort at all, want %q", tt.want)
			}
			assert.Nil(t, got.ExtraFields.Lookup("reasoning_effort"), "clamp must strip the flat field it replaced")
		})
	}
}

// Under "none" every sent effort floors to "low"; with injection disabled nothing is sent.
func TestWithinEffortCeiling_NoneCeilingAlwaysFloors(t *testing.T) {
	tests := []struct {
		name      string
		reasoning *core.Reasoning
		want      string
	}{
		{name: "injected default", want: "low"},
		{name: "explicit none", reasoning: &core.Reasoning{Effort: "none"}, want: "low"},
		{name: "explicit minimal", reasoning: &core.Reasoning{Effort: "minimal"}, want: "low"},
		{name: "explicit max", reasoning: &core.Reasoning{Effort: "max"}, want: "low"},
		{name: "explicit off floors like every sent effort", reasoning: &core.Reasoning{Effort: "off"}, want: "low"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &core.ChatRequest{Model: "deepseek/deepseek-v4.1-flash", Reasoning: tt.reasoning}
			ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "none"})

			got := withinEffortCeiling(ctx, req, "low")

			if tt.want == "" {
				require.Same(t, req, got)
				if req.Reasoning != nil {
					require.NotNil(t, got.Reasoning)
					assert.Equal(t, req.Reasoning.Effort, got.Reasoning.Effort)
				}
				return
			}
			require.NotNil(t, got.Reasoning)
			assert.Equal(t, tt.want, got.Reasoning.Effort)
			assert.Nil(t, got.ExtraFields.Lookup("reasoning_effort"))
		})
	}
}

// A "minimal" ceiling never sends "off" upstream: "low" is the floor
// the whole fleet accepts, and an explicit client "none" under any
// non-none ceiling still maps to "off" (kept, client choice).
func TestWithinEffortCeiling_MinimalCeilingFloorsToLow(t *testing.T) {
	tests := []struct {
		name      string
		reasoning *core.Reasoning
		want      string
	}{
		{name: "injected default", want: "low"},
		{name: "explicit minimal", reasoning: &core.Reasoning{Effort: "minimal"}, want: "low"},
		{name: "explicit low", reasoning: &core.Reasoning{Effort: "low"}, want: "low"},
		{name: "explicit max", reasoning: &core.Reasoning{Effort: "max"}, want: "low"},
		{name: "explicit none maps to off, kept", reasoning: &core.Reasoning{Effort: "none"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &core.ChatRequest{Model: "deepseek/deepseek-v4.1-flash", Reasoning: tt.reasoning}
			ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: " MINIMAL "})

			got := withinEffortCeiling(ctx, req, "low")

			if tt.want == "" {
				require.Same(t, req, got)
				if req.Reasoning != nil {
					require.NotNil(t, got.Reasoning)
					assert.Equal(t, req.Reasoning.Effort, got.Reasoning.Effort)
				}
				return
			}
			require.NotNil(t, got.Reasoning)
			assert.Equal(t, tt.want, got.Reasoning.Effort)
		})
	}
}
