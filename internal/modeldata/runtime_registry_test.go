package modeldata

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestRuntimeRegistrySlimInheritanceAndTraits(t *testing.T) {
	// Slim models.min.json omits identical pricing/context/capabilities/behavior
	// fields on provider_models while preserving overrides and disabled entries.
	raw := []byte(`{
		"version": 1,
		"updated_at": "2026-12-31T00:00:00Z",
		"providers": {
			"openai": {"display_name": "OpenAI", "api_type": "openai"},
			"opencode_zen": {"display_name": "OpenCode", "api_type": "openai"}
		},
		"models": {
			"gpt-5.5": {
				"display_name": "GPT-5.5",
				"owned_by": "openai",
				"family": "gpt",
				"modes": ["chat", "responses"],
				"context_window": 400000,
				"max_output_tokens": 128000,
				"capabilities": {"reasoning": true, "function_calling": true, "structured_output": true},
				"behavior": {
					"thinking_mode": "default_on",
					"thinking_style": "effort",
					"reasoning_efforts": ["none", "low", "medium", "high", "xhigh"],
					"default_reasoning_effort": "medium",
					"sampling": "when_reasoning_off",
					"stop_sequences": "emulated",
					"uses_max_completion_tokens": true
				},
				"pricing": {"currency": "USD", "input_per_mtok": 1.25, "output_per_mtok": 10.0}
			},
			"qwen3.7-max": {
				"display_name": "Qwen 3.7 Max",
				"family": "qwen",
				"modes": ["chat"],
				"capabilities": {"reasoning": true}
			},
			"retired-model": {
				"display_name": "Retired",
				"modes": ["chat"]
			}
		},
		"provider_models": {
			"openai/gpt-5.5": {
				"model_ref": "gpt-5.5",
				"enabled": true
			},
			"opencode_zen/qwen3.7-max": {
				"model_ref": "qwen3.7-max",
				"enabled": true,
				"endpoints": ["/v1/messages"]
			},
			"openai/retired-alias": {
				"model_ref": "retired-model",
				"enabled": false
			}
		}
	}`)

	list, err := Parse(raw)
	require.NoError(t, err)

	gptMeta := Resolve(list, "openai", "gpt-5.5")
	require.NotNil(t, gptMeta)
	require.NotNil(t, gptMeta.Pricing)
	require.NotNil(t, gptMeta.Pricing.InputPerMtok)
	assert.InDelta(t, 1.25, *gptMeta.Pricing.InputPerMtok, 1e-9)
	require.NotNil(t, gptMeta.ContextWindow)
	assert.Equal(t, 400000, *gptMeta.ContextWindow)

	gptTraits := core.CompileModelRuntimeTraits("openai", "gpt-5.5", gptMeta)
	assert.Equal(t, "gpt", gptTraits.Family)
	assert.Equal(t, core.ThinkingDefaultOn, gptTraits.ThinkingMode)
	assert.Equal(t, core.StopSequencesEmulated, gptTraits.StopSequences)
	assert.True(t, gptTraits.Has(core.TraitUsesMaxCompletionTokens))
	assert.True(t, gptTraits.Has(core.TraitSupportsResponses))

	qwenMeta := Resolve(list, "opencode_zen", "qwen3.7-max")
	require.NotNil(t, qwenMeta)
	assert.Equal(t, []string{"/v1/messages"}, qwenMeta.Endpoints)
	qwenTraits := core.CompileModelRuntimeTraits("custom", "qwen3.7-max", qwenMeta)
	assert.True(t, qwenTraits.Has(core.TraitSupportsMessagesEndpoint))

	assert.Nil(t, Resolve(list, "openai", "retired-alias"), "disabled provider_models must not resolve")
}

func TestSiblingGeneratedModelsMinJSON(t *testing.T) {
	siblingPath := filepath.Clean("../../../ai-model-list/models.min.json")
	raw, err := os.ReadFile(siblingPath)
	if err != nil {
		t.Skipf("sibling models.min.json not present at %s: %v", siblingPath, err)
	}
	list, err := Parse(raw)
	require.NoError(t, err)
	require.NotEmpty(t, list.Models)
	require.NotEmpty(t, list.ProviderModels)

	opusMeta := Resolve(list, "anthropic", "claude-opus-4-6")
	require.NotNil(t, opusMeta)
	opusTraits := core.CompileModelRuntimeTraits("anthropic", "claude-opus-4-6", opusMeta)
	assert.Equal(t, "claude", opusTraits.Family)
	assert.Equal(t, core.ThinkingStyleAdaptive, opusTraits.ThinkingStyle)
	mapped, keep := opusTraits.ClampEffort("xhigh")
	assert.True(t, keep)
	assert.Equal(t, "high", mapped)
	_, keepNone := opusTraits.ClampEffort("none")
	assert.False(t, keepNone)

	gemProMeta := Resolve(list, "gemini", "gemini-2.5-pro")
	require.NotNil(t, gemProMeta)
	gemProTraits := core.CompileModelRuntimeTraits("gemini", "gemini-2.5-pro", gemProMeta)
	assert.Equal(t, core.ThinkingAlwaysOn, gemProTraits.ThinkingMode)
	assert.Equal(t, core.ThinkingStyleBudget, gemProTraits.ThinkingStyle)
	assert.Equal(t, int32(128), gemProTraits.MinThinkingBudget)
}
