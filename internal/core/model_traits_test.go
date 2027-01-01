package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelRuntimeTraits_ClampEffortDistinguishesThinkingModes(t *testing.T) {
	// 1. On-demand thinker (Claude 4.6): "none" omits thinking (keep=false),
	// "xhigh" downgrades to "high" rather than escalating to uncapped "max".
	c46 := CompileModelRuntimeTraits("anthropic", "claude-opus-4-6", nil)
	assert.Equal(t, ThinkingOnDemand, c46.ThinkingMode)
	mapped, keep := c46.ClampEffort("none")
	assert.False(t, keep)
	assert.Empty(t, mapped)
	mapped, keep = c46.ClampEffort("xhigh")
	assert.True(t, keep)
	assert.Equal(t, "high", mapped)

	// 2. Default-on thinker (DeepSeek V4): "none" emits explicit "none", "low" rounds up to "high".
	ds := CompileModelRuntimeTraits("deepseek", "deepseek-v4", nil)
	assert.Equal(t, ThinkingDefaultOn, ds.ThinkingMode)
	mapped, keep = ds.ClampEffort("none")
	assert.True(t, keep)
	assert.Equal(t, "none", mapped)
	mapped, keep = ds.ClampEffort("low")
	assert.True(t, keep)
	assert.Equal(t, "high", mapped)

	// 3. Always-on thinker (GLM-5.3): "none" clamps to "low", "medium" to "high", "xhigh" to "max".
	glm := CompileModelRuntimeTraits("zai", "glm-5.3", nil)
	assert.Equal(t, ThinkingAlwaysOn, glm.ThinkingMode)
	mapped, keep = glm.ClampEffort("none")
	assert.True(t, keep)
	assert.Equal(t, "low", mapped)
	mapped, keep = glm.ClampEffort("medium")
	assert.True(t, keep)
	assert.Equal(t, "high", mapped)
	mapped, keep = glm.ClampEffort("xhigh")
	assert.True(t, keep)
	assert.Equal(t, "max", mapped)

	// 4. Non-reasoning model (GPT-4o): all efforts are dropped.
	g4o := CompileModelRuntimeTraits("openai", "gpt-4o", nil)
	assert.Equal(t, ThinkingUnsupported, g4o.ThinkingMode)
	_, keep = g4o.ClampEffort("low")
	assert.False(t, keep)
	_, keep = g4o.ClampEffort("none")
	assert.False(t, keep)
}

func TestCompileModelRuntimeTraits_MetadataOverridesFallback(t *testing.T) {
	meta := &ModelMetadata{
		OwnedBy:   "custom-lab",
		Family:    "custom-fam",
		Endpoints: []string{"/v1/messages", "/v1/responses"},
		Capabilities: map[string]bool{
			"structured_output": true,
			"pdf_input":         true,
		},
		Behavior: &ModelBehavior{
			ThinkingMode:                "always_on",
			ThinkingStyle:               "adaptive",
			ReasoningEfforts:            []string{"low", "high"},
			DefaultReasoningEffort:      "high",
			Sampling:                    "none",
			StopSequences:               "emulated",
			ForcedToolChoice:            new(false),
			ChatToolsRequireNoReasoning: new(true),
			UsesMaxCompletionTokens:     new(true),
			MidTurnSystemMessages:       new(true),
			PromptCacheMinTokens:        new(256),
			ExplicitPromptCache:         new(true),
		},
	}

	ctx := WithModelMetadata(context.Background(), "openai", "brand-new-model", meta)
	traits := ResolveModelTraits(ctx, "openai", "brand-new-model")

	assert.Equal(t, "custom-fam", traits.Family)
	assert.Equal(t, "custom-lab", traits.OwnedBy)
	assert.Equal(t, ThinkingAlwaysOn, traits.ThinkingMode)
	assert.Equal(t, ThinkingStyleAdaptive, traits.ThinkingStyle)
	assert.Equal(t, SamplingNone, traits.Sampling)
	assert.Equal(t, StopSequencesEmulated, traits.StopSequences)
	assert.Equal(t, int32(256), traits.PromptCacheMinTokens)
	assert.True(t, traits.Has(TraitSupportsMessagesEndpoint|TraitSupportsResponses|TraitExplicitPromptCache|
		TraitForcedToolChoiceRejected|TraitChatToolsRequireNoReasoning|TraitUsesMaxCompletionTokens|
		TraitMidTurnSystemMessages|TraitSupportsStructuredOutput|TraitSupportsPDFInput))

	mapped, keep := traits.ClampEffort("medium")
	assert.True(t, keep)
	assert.Equal(t, "high", mapped)
}

func TestModelTraitsEdgeCases(t *testing.T) {
	t.Run("MergeBehavior with empty base does not panic", func(t *testing.T) {
		merged := MergeBehavior(&ModelBehavior{}, &ModelBehavior{ThinkingMode: "always_on"})
		require.NotNil(t, merged)
		assert.Equal(t, "always_on", merged.ThinkingMode)
	})

	t.Run("BareModelID strips Bedrock Mantle openai prefix", func(t *testing.T) {
		assert.Equal(t, "gpt-5.6-sol", BareModelID("openai.gpt-5.6-sol"))
		traits := CompileModelRuntimeTraits("bedrock-mantle", "openai.gpt-5.6-sol", nil)
		assert.Equal(t, "gpt", traits.Family)
	})

	t.Run("explicit endpoints clear inferred messages route", func(t *testing.T) {
		inferred := CompileModelRuntimeTraits("opencode_go", "qwen3.7-max", nil)
		assert.True(t, inferred.Has(TraitSupportsMessagesEndpoint))

		explicit := CompileModelRuntimeTraits("opencode_go", "qwen3.7-max", &ModelMetadata{
			Endpoints: []string{"/v1/chat/completions"},
		})
		assert.False(t, explicit.Has(TraitSupportsMessagesEndpoint))

		gptChatOnly := CompileModelRuntimeTraits("openai", "gpt-5.5", &ModelMetadata{
			Modes:     []string{"chat", "responses"},
			Endpoints: []string{"/v1/chat/completions"},
		})
		assert.False(t, gptChatOnly.Has(TraitSupportsResponses))
	})

	t.Run("Groq fallback restricts reasoning to gpt-oss and qwen3", func(t *testing.T) {
		r1 := CompileModelRuntimeTraits("groq", "deepseek-r1-distill-llama-70b", nil)
		assert.Equal(t, ThinkingUnsupported, r1.ThinkingMode)

		flashLite := CompileModelRuntimeTraits("gemini", "gemini-2.5-flash-lite", nil)
		assert.Equal(t, ThinkingOnDemand, flashLite.ThinkingMode)
	})

	t.Run("DecodeInlineTextDataURL accepts quoted UTF-8 charset", func(t *testing.T) {
		text, ok := DecodeInlineTextDataURL(`data:text/plain;charset="utf-8";base64,aGVsbG8=`)
		assert.True(t, ok)
		assert.Equal(t, "hello", text)

		_, ok = DecodeInlineTextDataURL("data:text/plain;base64")
		assert.False(t, ok)
	})
}
