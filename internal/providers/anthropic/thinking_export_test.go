package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestThinkingFor(t *testing.T) {
	flat := func(effort string) core.UnknownJSONFields {
		return core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"` + effort + `"`)})
	}
	tests := []struct {
		name   string
		model  string
		req    *core.ChatRequest
		want   Thinking
		wantOK bool
	}{
		{name: "no effort", model: "claude-opus-4-8", req: &core.ChatRequest{}},
		{
			name:   "manual budget",
			model:  "claude-sonnet-4-5-20250929",
			req:    &core.ChatRequest{ExtraFields: flat("medium")},
			want:   Thinking{Type: "enabled", BudgetTokens: 10000},
			wantOK: true,
		},
		{
			name:   "adaptive effort, lowered to what the model takes",
			model:  "claude-opus-4-6",
			req:    &core.ChatRequest{Reasoning: &core.Reasoning{Effort: "xhigh"}},
			want:   Thinking{Type: "adaptive", Effort: "high"},
			wantOK: true,
		},
		{
			name:   "summary on a model that thinks by default",
			model:  "claude-sonnet-5",
			req:    &core.ChatRequest{Reasoning: &core.Reasoning{Summary: "auto"}},
			want:   Thinking{Type: "adaptive", Display: "summarized"},
			wantOK: true,
		},
		{
			name:  "summary alone never turns thinking on",
			model: "claude-sonnet-4-5-20250929",
			req:   &core.ChatRequest{Reasoning: &core.Reasoning{Summary: "auto"}},
		},
		{
			name:   "none disables default thinking",
			model:  "claude-sonnet-5",
			req:    &core.ChatRequest{Reasoning: &core.Reasoning{Effort: "none", Summary: "auto"}},
			want:   Thinking{Type: "disabled"},
			wantOK: true,
		},
		{
			name:   "none is low on a model that always thinks",
			model:  "claude-opus-5-5",
			req:    &core.ChatRequest{ExtraFields: flat("none")},
			want:   Thinking{Type: "adaptive", Effort: "low"},
			wantOK: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ThinkingFor(tt.model, tt.req)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestThinkingForWithContext_CapDefaultAndMetadataBehavior(t *testing.T) {
	t.Run("omitted effort runs upstream default when CapDefaultReasoningEffort is false", func(t *testing.T) {
		ctx := core.WithRequestCeilings(t.Context(), core.RequestCeilings{
			ReasoningEffort:           "none",
			CapDefaultReasoningEffort: false,
		})
		_, ok := ThinkingForWithContext(ctx, "claude-opus-5", &core.ChatRequest{Model: "claude-opus-5"})
		assert.False(t, ok)
	})

	t.Run("CapDefaultReasoningEffort disables default-on thinking under none ceiling", func(t *testing.T) {
		ctx := core.WithRequestCeilings(t.Context(), core.RequestCeilings{
			ReasoningEffort:           "none",
			CapDefaultReasoningEffort: true,
		})
		got, ok := ThinkingForWithContext(ctx, "claude-opus-5", &core.ChatRequest{Model: "claude-opus-5"})
		assert.True(t, ok)
		assert.Equal(t, Thinking{Type: "disabled"}, got)
	})

	t.Run("CapDefaultReasoningEffort clamps always-on thinking to lowest positive effort", func(t *testing.T) {
		ctx := core.WithRequestCeilings(t.Context(), core.RequestCeilings{
			ReasoningEffort:           "none",
			CapDefaultReasoningEffort: true,
		})
		got, ok := ThinkingForWithContext(ctx, "claude-opus-5-5", &core.ChatRequest{Model: "claude-opus-5-5"})
		assert.True(t, ok)
		assert.Equal(t, Thinking{Type: "adaptive", Effort: "low"}, got)
	})

	t.Run("metadata behavior drives unknown future model without hardcoded prefix", func(t *testing.T) {
		meta := &core.ModelMetadata{
			Family: "claude",
			Behavior: &core.ModelBehavior{
				ThinkingMode:     "always_on",
				ThinkingStyle:    "adaptive",
				ReasoningEfforts: []string{"medium", "high"},
				Sampling:         "none",
			},
		}
		ctx := core.WithModelMetadata(t.Context(), "anthropic", "custom-claude-next", meta)
		got, ok := ThinkingForWithContext(ctx, "custom-claude-next", &core.ChatRequest{
			Model:     "custom-claude-next",
			Reasoning: &core.Reasoning{Effort: "none"},
		})
		assert.True(t, ok)
		assert.Equal(t, Thinking{Type: "adaptive", Effort: "medium"}, got)
		assert.True(t, RejectsSamplingParametersWithContext(ctx, "custom-claude-next"))
	})
}
