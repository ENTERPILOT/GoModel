package providers

import (
	"context"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestAdaptChatEffortFromTraits_FlatAndNestedParity(t *testing.T) {
	flatReq := func(model, effort string) *core.ChatRequest {
		return &core.ChatRequest{
			Model:       model,
			ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"` + effort + `"`)}),
		}
	}

	tests := []struct {
		name         string
		providerType string
		req          *core.ChatRequest
		wantEffort   string // "" means absent
	}{
		{
			name:         "zai glm-5.3 clamps flat none to low",
			providerType: "zai",
			req:          flatReq("glm-5.3", "none"),
			wantEffort:   "low",
		},
		{
			name:         "groq llama drops flat reasoning_effort",
			providerType: "groq",
			req:          flatReq("llama-3.3-70b-versatile", "none"),
		},
		{
			name:         "groq gpt-oss clamps flat none to low",
			providerType: "groq",
			req:          flatReq("openai/gpt-oss-20b", "none"),
			wantEffort:   "low",
		},
		{
			name:         "xai grok-3 drops flat reasoning_effort",
			providerType: "xai",
			req:          flatReq("grok-3", "none"),
		},
		{
			name:         "xai grok-4.5 preserves flat none",
			providerType: "xai",
			req:          flatReq("grok-4.5", "none"),
			wantEffort:   "none",
		},
		{
			name:         "deepseek preserves flat none to disable default thinking",
			providerType: "deepseek",
			req:          flatReq("deepseek-v4", "none"),
			wantEffort:   "none",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapted, _, err := AdaptChatEffortFromTraits(context.Background(), tt.req, tt.providerType)
			require.NoError(t, err)
			assert.Nil(t, adapted.Reasoning)
			assert.Equal(t, tt.wantEffort, SentEffort(adapted))

			nested := &core.ChatRequest{
				Model:     tt.req.Model,
				Reasoning: &core.Reasoning{Effort: "none"},
			}
			adaptedNested, _, err := AdaptChatEffortFromTraits(context.Background(), nested, tt.providerType)
			require.NoError(t, err)
			assert.Nil(t, adaptedNested.Reasoning)
			assert.Equal(t, tt.wantEffort, SentEffort(adaptedNested))
		})
	}
}

func TestEffectiveChatEffort_CapDefaultReasoningEffort(t *testing.T) {
	req := &core.ChatRequest{Model: "deepseek-v4"}

	t.Run("disabled by default lets model use upstream default", func(t *testing.T) {
		ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{
			ReasoningEffort:           "none",
			CapDefaultReasoningEffort: false,
		})
		adapted, _, err := AdaptChatEffortFromTraits(ctx, req, "deepseek")
		require.NoError(t, err)
		assert.Empty(t, SentEffort(adapted))
	})

	t.Run("enabled injects ceiling on default_on model", func(t *testing.T) {
		ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{
			ReasoningEffort:           "none",
			CapDefaultReasoningEffort: true,
		})
		adapted, _, err := AdaptChatEffortFromTraits(ctx, req, "deepseek")
		require.NoError(t, err)
		assert.Equal(t, "none", SentEffort(adapted))
	})

	t.Run("enabled clamps always_on model to lowest positive effort", func(t *testing.T) {
		ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{
			ReasoningEffort:           "none",
			CapDefaultReasoningEffort: true,
		})
		adapted, _, err := AdaptChatEffortFromTraits(ctx, &core.ChatRequest{Model: "glm-5.3"}, "zai")
		require.NoError(t, err)
		assert.Equal(t, "low", SentEffort(adapted))
	})

	t.Run("enabled leaves on_demand model untouched when omitted", func(t *testing.T) {
		meta := &core.ModelMetadata{
			Behavior: &core.ModelBehavior{
				ThinkingMode:     "on_demand",
				ThinkingStyle:    "effort",
				ReasoningEfforts: []string{"low", "high"},
			},
		}
		ctx := core.WithModelMetadata(context.Background(), "custom", "on-demand-m", meta)
		ctx = core.WithRequestCeilings(ctx, core.RequestCeilings{
			ReasoningEffort:           "low",
			CapDefaultReasoningEffort: true,
		})
		adapted, _, err := AdaptChatEffortFromTraits(ctx, &core.ChatRequest{Model: "on-demand-m"}, "custom")
		require.NoError(t, err)
		assert.Empty(t, SentEffort(adapted))
	})
}
