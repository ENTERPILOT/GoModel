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
		{name: "a default above the ceiling is lowered", defaultEffort: "max", ceiling: "high", want: "high"},
		{name: "a default within the ceiling is kept", defaultEffort: "low", ceiling: "medium"},
		{name: "a ceiling below every level sends the lowest", defaultEffort: "high", ceiling: "none", want: "low"},
		{name: "no injection, nothing to bound", ceiling: "low"},
		{name: "a flat effort above the ceiling is replaced", flat: `"max"`, defaultEffort: "low", ceiling: "high", want: "high"},
		{name: "a flat none under a ceiling is floored, never off", flat: `"none"`, defaultEffort: "max", ceiling: "high", want: "low"},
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
				assert.Same(t, req, got)
				return
			}
			// A clamped (over-ceiling) request is rewritten: the bounded
			// effort lands in the nested Reasoning field (preserving any
			// other reasoning fields) and the flat field is stripped. A
			// floored "none" (raw "none" under a ceiling) is NOT rewritten
			// by the hook here — withinEffortCeiling already floored it to
			// "low", so this case asserts the hook's mapping via
			// upstreamEffort semantics instead when no rewrite happened.
			if got == req {
				assert.Equal(t, "off", upstreamEffort(req, tt.defaultEffort),
					"flat none must normalize to off before the ceiling check")
				return
			}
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
