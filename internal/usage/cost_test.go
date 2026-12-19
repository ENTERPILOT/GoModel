package usage

import (
	"math"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/require"
)

func TestCalculateGranularCost_NilPricing(t *testing.T) {
	result := CalculateGranularCost(100, 50, nil, "openai", nil)
	require.Nil(t, result.InputCost)
	require.Nil(t, result.OutputCost)
	require.Nil(t, result.TotalCost)
	require.Empty(t, result.Caveat)
}

func TestCalculateGranularCost_BaseOnly(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(3.0),
		OutputPerMtok: new(15.0),
	}
	result := CalculateGranularCost(1_000_000, 500_000, nil, "openai", pricing)

	assertCostNear(t, "InputCost", result.InputCost, 3.0)
	assertCostNear(t, "OutputCost", result.OutputCost, 7.5)
	assertCostNear(t, "TotalCost", result.TotalCost, 10.5)
	require.Empty(t, result.Caveat)
}

func TestCalculateGranularCost_OpenAI_CachedAndReasoning(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:           new(2.50),
		OutputPerMtok:          new(10.0),
		CachedInputPerMtok:     new(1.25),
		ReasoningOutputPerMtok: new(15.0),
	}
	rawData := map[string]any{
		"cached_tokens":    200_000,
		"reasoning_tokens": 100_000,
	}
	result := CalculateGranularCost(500_000, 300_000, rawData, "openai", pricing)

	// Input: 500k * 2.50/1M + 200k * (1.25-2.50)/1M = 1.25 - 0.25 = 1.00
	assertCostNear(t, "InputCost", result.InputCost, 1.00)
	// Output: 300k * 10.0/1M + 100k * (15.0-10.0)/1M = 3.0 + 0.5 = 3.5
	assertCostNear(t, "OutputCost", result.OutputCost, 3.5)
	assertCostNear(t, "TotalCost", result.TotalCost, 4.5)
	require.Empty(t, result.Caveat)
}

func TestCalculateGranularCost_OpenAI_CacheWriteTokens(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(2.0),
		OutputPerMtok:      new(10.0),
		CachedInputPerMtok: new(0.2),
		CacheWritePerMtok:  new(2.5),
	}
	rawData := map[string]any{
		"prompt_cached_tokens":      800_000,
		"prompt_cache_write_tokens": 150_000,
	}
	result := CalculateGranularCost(1_000_000, 0, rawData, "openai", pricing)

	// Input: 1M * 2.0/1M + 800k * (0.2-2.0)/1M + 150k * (2.5-2.0)/1M = 2.0 - 1.44 + 0.075
	assertCostNear(t, "InputCost", result.InputCost, 0.635)
	require.Empty(t, result.Caveat)
}

func TestCalculateGranularCost_OpenAI_AudioTokens(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(2.50),
		OutputPerMtok:      new(10.0),
		AudioInputPerMtok:  new(100.0),
		AudioOutputPerMtok: new(200.0),
	}
	rawData := map[string]any{
		"prompt_audio_tokens":     50_000,
		"completion_audio_tokens": 30_000,
	}
	result := CalculateGranularCost(100_000, 80_000, rawData, "openai", pricing)

	// Input: 100k * 2.50/1M + 50k * (100-2.50)/1M = 0.25 + 4.875 = 5.125
	assertCostNear(t, "InputCost", result.InputCost, 5.125)
	// Output: 80k * 10/1M + 30k * (200-10)/1M = 0.80 + 5.70 = 6.50
	assertCostNear(t, "OutputCost", result.OutputCost, 6.50)
}

func TestCalculateGranularCost_Anthropic_CacheTokens(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(3.0),
		OutputPerMtok:      new(15.0),
		CachedInputPerMtok: new(0.30),
		CacheWritePerMtok:  new(3.75),
	}
	rawData := map[string]any{
		"cache_read_input_tokens":     int64(100_000),
		"cache_creation_input_tokens": 50_000,
	}
	result := CalculateGranularCost(200_000, 100_000, rawData, "anthropic", pricing)

	// Input: 200k * 3.0/1M + 100k * 0.30/1M + 50k * 3.75/1M = 0.60 + 0.03 + 0.1875 = 0.8175
	assertCostNear(t, "InputCost", result.InputCost, 0.8175)
	// Output: 100k * 15.0/1M = 1.5
	assertCostNear(t, "OutputCost", result.OutputCost, 1.5)
}

func TestCalculateGranularCost_Anthropic_CacheWriteTTL(t *testing.T) {
	tests := []struct {
		name      string
		rate1h    *float64
		rawData   map[string]any
		wantInput float64
	}{
		{
			name:    "no ttl split prices every write at the 5m rate",
			rate1h:  new(8.0),
			rawData: map[string]any{"cache_creation_input_tokens": 19_743},
			// 2 * 4/1M + 19,743 * 5/1M
			wantInput: 0.098723,
		},
		{
			name:   "1h writes priced at the 1h rate",
			rate1h: new(8.0),
			rawData: map[string]any{
				"cache_creation_input_tokens":              19_743,
				"cache_creation_ephemeral_1h_input_tokens": 19_743,
			},
			// 2 * 4/1M + 19,743 * 8/1M
			wantInput: 0.157952,
		},
		{
			name:   "mixed ttl writes priced at their own rates",
			rate1h: new(8.0),
			rawData: map[string]any{
				"cache_creation_input_tokens":              300_000,
				"cache_creation_ephemeral_5m_input_tokens": 100_000,
				"cache_creation_ephemeral_1h_input_tokens": 200_000,
			},
			// 2 * 4/1M + 100k * 5/1M + 200k * 8/1M
			wantInput: 2.100008,
		},
		{
			name: "missing 1h rate falls back to the 5m rate",
			rawData: map[string]any{
				"cache_creation_input_tokens":              19_743,
				"cache_creation_ephemeral_1h_input_tokens": 19_743,
			},
			wantInput: 0.098723,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pricing := &core.ModelPricing{
				InputPerMtok:        new(4.0),
				OutputPerMtok:       new(20.0),
				CacheWritePerMtok:   new(5.0),
				CacheWrite1hPerMtok: tt.rate1h,
			}

			result := CalculateGranularCost(2, 252, tt.rawData, "anthropic", pricing)

			assertCostNear(t, "InputCost", result.InputCost, tt.wantInput)
			assertCostNear(t, "OutputCost", result.OutputCost, 0.00504)
			require.Empty(t, result.Caveat)
		})
	}
}

func TestCalculateGranularCost_Anthropic_ThinkingTokens(t *testing.T) {
	tests := []struct {
		name          string
		reasoningRate *float64
		wantOutput    float64
	}{
		{name: "base output rate", wantOutput: 1.5},
		{name: "distinct reasoning rate", reasoningRate: new(30.0), wantOutput: 1.8},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pricing := &core.ModelPricing{
				InputPerMtok:           new(3.0),
				OutputPerMtok:          new(15.0),
				ReasoningOutputPerMtok: tt.reasoningRate,
			}
			// The translated paths record completion_reasoning_tokens; native
			// Messages streams record completion_thinking_tokens.
			for _, key := range []string{"completion_reasoning_tokens", "completion_thinking_tokens"} {
				rawData := map[string]any{key: 20_000}

				result := CalculateGranularCost(200_000, 100_000, rawData, "anthropic", pricing)

				assertCostNear(t, "InputCost", result.InputCost, 0.6)
				assertCostNear(t, "OutputCost", result.OutputCost, tt.wantOutput)
				require.Empty(t, result.Caveat, key)
			}
		})
	}
}

func TestCalculateGranularCost_Gemini_ThoughtTokens(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:           new(1.25),
		OutputPerMtok:          new(5.0),
		CachedInputPerMtok:     new(0.3125),
		ReasoningOutputPerMtok: new(10.0),
	}
	rawData := map[string]any{
		"cached_tokens":  50_000,
		"thought_tokens": int(75_000),
	}
	result := CalculateGranularCost(100_000, 200_000, rawData, "gemini", pricing)

	// Input: 100k * 1.25/1M + 50k * (0.3125-1.25)/1M = 0.125 - 0.046875 = 0.078125
	assertCostNear(t, "InputCost", result.InputCost, 0.078125)
	// Output: 200k * 5.0/1M + 75k * (10.0-5.0)/1M = 1.0 + 0.375 = 1.375
	assertCostNear(t, "OutputCost", result.OutputCost, 1.375)
}

func TestCalculateGranularCost_Gemini_PromptCachedTokens(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(0.30),
		OutputPerMtok:      new(2.5),
		CachedInputPerMtok: new(0.03),
	}
	rawData := map[string]any{
		"prompt_cached_tokens": 11_240,
	}
	result := CalculateGranularCost(11_653, 1, rawData, "gemini", pricing)

	// Input: 11653 * 0.30/1M + 11240 * (0.03-0.30)/1M
	assertCostNear(t, "InputCost", result.InputCost, 0.0004611)
	require.Empty(t, result.Caveat)
}

func TestCalculateGranularCost_Gemini_NativeUsageAliases(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:           new(0.30),
		OutputPerMtok:          new(2.50),
		CachedInputPerMtok:     new(0.03),
		ReasoningOutputPerMtok: new(5.00),
	}
	rawData := map[string]any{
		"cached_content_token_count":  50_000,
		"prompt_cached_tokens":        50_000,
		"thoughts_token_count":        20_000,
		"completion_reasoning_tokens": 20_000,
		"tool_use_prompt_token_count": 1000,
	}
	result := CalculateGranularCost(100_000, 120_000, rawData, "gemini", pricing)

	// Input: 100k * 0.30/1M + 50k * (0.03-0.30)/1M
	assertCostNear(t, "InputCost", result.InputCost, 0.0165)
	// Output: 120k * 2.50/1M + 20k * (5.00-2.50)/1M
	assertCostNear(t, "OutputCost", result.OutputCost, 0.35)
	assertCostNear(t, "TotalCost", result.TotalCost, 0.3665)
	require.Empty(t, result.Caveat)
}

func TestCalculateGranularCost_Gemini_AudioTokens(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(0.30),
		OutputPerMtok:      new(2.50),
		AudioInputPerMtok:  new(1.00),
		AudioOutputPerMtok: new(12.00),
	}
	rawData := map[string]any{
		"prompt_audio_tokens":     30_000,
		"completion_audio_tokens": 10_000,
	}
	result := CalculateGranularCost(100_000, 40_000, rawData, "gemini", pricing)

	// Input: 100k * 0.30/1M + 30k * (1.00-0.30)/1M
	assertCostNear(t, "InputCost", result.InputCost, 0.051)
	// Output: 40k * 2.50/1M + 10k * (12.00-2.50)/1M
	assertCostNear(t, "OutputCost", result.OutputCost, 0.195)
}

func TestCalculateGranularCost_TieredPricingUsesPromptTokenThreshold(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.25),
		OutputPerMtok: new(10.0),
		Tiers: []core.ModelPricingTier{
			{UpToTokens: new(200_000.0), InputPerMtok: new(1.25), OutputPerMtok: new(10.0)},
			{UpToTokens: new(1_048_576.0), InputPerMtok: new(2.50), OutputPerMtok: new(15.0)},
		},
	}
	result := CalculateGranularCost(250_000, 10_000, nil, "gemini", pricing)

	assertCostNear(t, "InputCost", result.InputCost, 0.625)
	assertCostNear(t, "OutputCost", result.OutputCost, 0.15)
	assertCostNear(t, "TotalCost", result.TotalCost, 0.775)
}

// xAI charges cached prompt tokens more past its long-context threshold too,
// so a tier carrying a cached rate replaces the base cached rate as well.
func TestCalculateGranularCost_TieredPricingAppliesCachedRate(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(2.0),
		CachedInputPerMtok: new(0.3),
		OutputPerMtok:      new(6.0),
		Tiers: []core.ModelPricingTier{
			{UpToTokens: new(200_000.0), InputPerMtok: new(2.0), CachedInputPerMtok: new(0.3), OutputPerMtok: new(6.0)},
			{UpToTokens: new(500_000.0), InputPerMtok: new(4.0), CachedInputPerMtok: new(0.6), OutputPerMtok: new(12.0)},
		},
	}
	rawData := map[string]any{"cached_tokens": 100_000}
	result := CalculateGranularCost(250_000, 10_000, rawData, "xai", pricing)

	// Input: 150k * 4.0/1M + 100k * 0.6/1M = 0.60 + 0.06
	assertCostNear(t, "InputCost", result.InputCost, 0.66)
	assertCostNear(t, "OutputCost", result.OutputCost, 0.12)
}

func TestCalculateGranularCost_XAI_ImageTokens(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(2.0),
		OutputPerMtok: new(10.0),
		InputPerImage: new(0.05), // $0.05 per image
	}
	rawData := map[string]any{
		"image_tokens": 3,
	}
	result := CalculateGranularCost(100_000, 50_000, rawData, "xai", pricing)

	// Input: 100k * 2.0/1M + 3 * 0.05 = 0.20 + 0.15 = 0.35
	assertCostNear(t, "InputCost", result.InputCost, 0.35)
}

func TestCalculateGranularCost_NilPricingFieldNoCaveat(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(2.50),
		OutputPerMtok: new(10.0),
		// CachedInputPerMtok is nil — base rate already covers cached tokens
	}
	rawData := map[string]any{
		"cached_tokens": 100_000,
	}
	result := CalculateGranularCost(500_000, 300_000, rawData, "openai", pricing)

	require.Empty(t, result.Caveat)

	// Base costs should still be calculated correctly without the adjustment
	assertCostNear(t, "InputCost", result.InputCost, 1.25)  // 500k * 2.50/1M
	assertCostNear(t, "OutputCost", result.OutputCost, 3.0) // 300k * 10.0/1M
}

func TestCalculateGranularCost_UnmappedTokenField(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(2.50),
		OutputPerMtok: new(10.0),
	}
	rawData := map[string]any{
		"some_new_tokens": 100,
	}
	result := CalculateGranularCost(100_000, 50_000, rawData, "openai", pricing)

	require.NotEmpty(t, result.Caveat)
	require.Equal(t, "unmapped token field: some_new_tokens", result.Caveat)
}

func TestCalculateGranularCost_PerRequestFee(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(0.0),
		OutputPerMtok: new(0.0),
		PerRequest:    new(0.01),
	}
	result := CalculateGranularCost(100, 50, nil, "openai", pricing)

	assertCostNear(t, "OutputCost", result.OutputCost, 0.01)
	assertCostNear(t, "TotalCost", result.TotalCost, 0.01)
}

func TestCalculateGranularCost_UnknownProvider(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.0),
		OutputPerMtok: new(2.0),
	}
	rawData := map[string]any{
		"custom_tokens": 100,
	}
	result := CalculateGranularCost(1_000_000, 500_000, rawData, "unknown_provider", pricing)

	// Base costs should still work
	assertCostNear(t, "InputCost", result.InputCost, 1.0)
	assertCostNear(t, "OutputCost", result.OutputCost, 1.0)
	// Unmapped token field should produce caveat
	require.Equal(t, "unmapped token field: custom_tokens", result.Caveat)
}

func TestCalculateGranularCost_ZeroTokenRawData(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(2.50),
		OutputPerMtok: new(10.0),
	}
	rawData := map[string]any{
		"cached_tokens": 0,
	}
	// Zero-value token fields should not produce caveats
	result := CalculateGranularCost(100_000, 50_000, rawData, "openai", pricing)
	require.Empty(t, result.Caveat)
}

func TestCalculateGranularCost_NonTokenField(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(2.50),
		OutputPerMtok: new(10.0),
	}
	rawData := map[string]any{
		"some_flag": true,
	}
	// Non-token fields should not produce caveats
	result := CalculateGranularCost(100_000, 50_000, rawData, "openai", pricing)
	require.Empty(t, result.Caveat)
}

func TestExtractInt(t *testing.T) {
	tests := []struct {
		name     string
		data     map[string]any
		key      string
		expected int
	}{
		{"float64", map[string]any{"k": float64(42)}, "k", 42},
		{"int", map[string]any{"k": 42}, "k", 42},
		{"int64", map[string]any{"k": int64(42)}, "k", 42},
		{"string", map[string]any{"k": "42"}, "k", 0},
		{"missing", map[string]any{}, "k", 0},
		{"nil map", nil, "k", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, extractInt(tt.data, tt.key))
		})
	}
}

func TestIsTokenField(t *testing.T) {
	tests := []struct {
		key      string
		expected bool
	}{
		{"cached_tokens", true},
		{"reasoning_tokens", true},
		{"prompt_token_count", true},
		{"some_flag", false},
		{"model", false},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			require.Equal(t, tt.expected, isTokenField(tt.key))
		})
	}
}

func TestCalculateGranularCost_XAI_PrefixedKeys(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:           new(2.0),
		OutputPerMtok:          new(10.0),
		CachedInputPerMtok:     new(0.50),
		ReasoningOutputPerMtok: new(15.0),
	}
	rawData := map[string]any{
		"prompt_cached_tokens":        200_000,
		"completion_reasoning_tokens": 100_000,
	}
	result := CalculateGranularCost(500_000, 300_000, rawData, "xai", pricing)

	// Input: 500k * 2.0/1M + 200k * (0.50-2.0)/1M = 1.0 - 0.30 = 0.70
	assertCostNear(t, "InputCost", result.InputCost, 0.70)
	// The output count passed in is complete, so reasoning is part of it.
	// Output: 300k * 10.0/1M + 100k * (15.0-10.0)/1M = 3.0 + 0.5 = 3.5
	assertCostNear(t, "OutputCost", result.OutputCost, 3.5)
	require.Empty(t, result.Caveat)
}

// xAI's chat completions report reasoning tokens beside completion_tokens,
// its Responses API inside output_tokens. The first four usage objects are
// the recorded ones (tests/contract/testdata/xai), priced at the rates their
// cost_in_usd_ticks were charged at, so the cost from token rates must equal
// the cost xAI reported, when the row is written and when it is repriced.
func TestXAIReasoningCostFollowsUsageShape(t *testing.T) {
	rates := core.ModelPricing{InputPerMtok: new(0.3), OutputPerMtok: new(0.5), CachedInputPerMtok: new(0.075)}
	reasoningRate := rates
	reasoningRate.ReasoningOutputPerMtok = new(1.5)

	tests := []struct {
		name                                    string
		endpoint                                string
		pricing                                 *core.ModelPricing
		input, output, total, cached, reasoning int
		want                                    float64
	}{
		{name: "chat completions", endpoint: "/v1/chat/completions", pricing: &rates, input: 10, output: 35, total: 420, cached: 3, reasoning: 375, want: 2_073_250.0 / xaiUSDTicksPerUSD},
		{name: "chat completions with parameters", endpoint: "/v1/chat/completions", pricing: &rates, input: 19, output: 6, total: 198, cached: 4, reasoning: 173, want: 943_000.0 / xaiUSDTicksPerUSD},
		{name: "responses", endpoint: "/v1/responses", pricing: &rates, input: 17, output: 276, total: 293, cached: 3, reasoning: 272, want: 1_424_250.0 / xaiUSDTicksPerUSD},
		{name: "streamed responses", endpoint: "/v1/responses", pricing: &rates, input: 17, output: 185, total: 202, cached: 3, reasoning: 181, want: 969_250.0 / xaiUSDTicksPerUSD},
		// Input: 8 * 0.3 + 4 * 0.075 = 2.7; output: 1 * 0.5 + 270 * 1.5 = 405.5 (per 1M)
		{name: "chat completions with a reasoning rate", endpoint: "/v1/chat/completions", pricing: &reasoningRate, input: 12, output: 1, total: 283, cached: 4, reasoning: 270, want: 0.0004082},
		// Input: 14 * 0.3 + 3 * 0.075 = 4.425; output: 4 * 0.5 + 272 * 1.5 = 410 (per 1M)
		{name: "responses with a reasoning rate", endpoint: "/v1/responses", pricing: &reasoningRate, input: 17, output: 276, total: 293, cached: 3, reasoning: 272, want: 0.000414425},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rawData := map[string]any{"prompt_cached_tokens": tt.cached, "completion_reasoning_tokens": tt.reasoning}

			entry := ExtractFromSSEUsage("id", tt.input, tt.output, tt.total, rawData, "req", "grok-3-mini", "xai", tt.endpoint, tt.pricing)
			require.NotNil(t, entry)
			assertCostNear(t, "TotalCost", entry.TotalCost, tt.want)
			require.Equal(t, tt.output, entry.OutputTokens, "the usage log keeps the count the provider reported")

			repriced := recalculateEntryCosts(recalculationEntry{
				Model: "grok-3-mini", Provider: "xai", Endpoint: tt.endpoint,
				InputTokens: tt.input, OutputTokens: tt.output, TotalTokens: tt.total, RawData: rawData,
			}, &recordingPricingResolver{pricing: tt.pricing})
			assertCostNear(t, "repriced TotalCost", repriced.TotalCost, tt.want)
		})
	}
}

func TestCalculateGranularCost_Groq_PromptCachedTokensAndReasoningBreakdown(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(0.075),
		OutputPerMtok:      new(0.30),
		CachedInputPerMtok: new(0.0375),
		// ReasoningOutputPerMtok intentionally nil: base output rate covers the model.
	}
	rawData := map[string]any{
		"prompt_cached_tokens":        1280,
		"completion_reasoning_tokens": 2,
	}
	result := CalculateGranularCost(1409, 4, rawData, "groq", pricing)

	// Input: 1409 * 0.075/1M + 1280 * (0.0375-0.075)/1M
	assertCostNear(t, "InputCost", result.InputCost, 0.000057675)
	assertCostNear(t, "OutputCost", result.OutputCost, 0.0000012)
	require.Empty(t, result.Caveat)
}

func TestCalculateGranularCost_OpenRouter_PromptCachedTokensAndReasoningBreakdown(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(1.05),
		OutputPerMtok:      new(3.50),
		CachedInputPerMtok: new(0.525),
		// ReasoningOutputPerMtok intentionally nil: base output rate covers the model.
	}
	rawData := map[string]any{
		"prompt_cached_tokens":        136_128,
		"completion_reasoning_tokens": 59,
	}
	result := CalculateGranularCost(161_490, 3_001, rawData, "openrouter", pricing)

	assertCostNear(t, "InputCost", result.InputCost, 0.0980973)
	assertCostNear(t, "OutputCost", result.OutputCost, 0.0105035)
	assertCostNear(t, "TotalCost", result.TotalCost, 0.1086008)
	require.Empty(t, result.Caveat)
}

func TestCalculateUsageCost_OpenRouterCreditsOverrideStaticPricing(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(100.0),
		OutputPerMtok: new(100.0),
	}
	rawData := map[string]any{
		"cost": 0.00014,
		"cost_details": map[string]any{
			"upstream_inference_prompt_cost":      0.00010,
			"upstream_inference_completions_cost": 0.00004,
		},
	}

	result := CalculateUsageCost(10, 4, rawData, "openrouter", pricing)

	assertCostNear(t, "InputCost", result.InputCost, 0.00010)
	assertCostNear(t, "OutputCost", result.OutputCost, 0.00004)
	assertCostNear(t, "TotalCost", result.TotalCost, 0.00014)
	require.Equal(t, CostSourceOpenRouterCredits, result.Source)
}

func TestCalculateUsageCost_OpenRouterCreditsWithoutMatchingSplitUsesTotalOnly(t *testing.T) {
	rawData := map[string]any{
		"cost": 0.00014,
		"cost_details": map[string]any{
			"upstream_inference_prompt_cost":      0.010,
			"upstream_inference_completions_cost": 0.020,
		},
	}

	result := CalculateUsageCost(10, 4, rawData, "openrouter", nil)

	require.Nil(t, result.InputCost)
	require.Nil(t, result.OutputCost)

	assertCostNear(t, "TotalCost", result.TotalCost, 0.00014)
	require.Equal(t, CostSourceOpenRouterCredits, result.Source)
}

func TestCalculateUsageCost_OpenRouterRejectsNonFiniteCreditCost(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.0),
		OutputPerMtok: new(2.0),
	}
	tests := []struct {
		name string
		cost float64
	}{
		{name: "nan", cost: math.NaN()},
		{name: "positive infinity", cost: math.Inf(1)},
		{name: "negative infinity", cost: math.Inf(-1)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rawData := map[string]any{"cost": test.cost}

			result := CalculateUsageCost(1_000_000, 500_000, rawData, "openrouter", pricing)

			assertCostNear(t, "InputCost", result.InputCost, 1.0)
			assertCostNear(t, "OutputCost", result.OutputCost, 1.0)
			assertCostNear(t, "TotalCost", result.TotalCost, 2.0)
			require.Equal(t, CostSourceModelPricing, result.Source)
		})
	}
}

func TestCalculateUsageCost_OpenRouterRejectsNonFiniteCreditCostSplit(t *testing.T) {
	tests := []struct {
		name       string
		inputCost  float64
		outputCost float64
	}{
		{name: "nan input", inputCost: math.NaN(), outputCost: 0.00004},
		{name: "infinite input", inputCost: math.Inf(1), outputCost: 0.00004},
		{name: "nan output", inputCost: 0.00010, outputCost: math.NaN()},
		{name: "infinite output", inputCost: 0.00010, outputCost: math.Inf(1)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rawData := map[string]any{
				"cost": 0.00014,
				"cost_details": map[string]any{
					"upstream_inference_prompt_cost":      test.inputCost,
					"upstream_inference_completions_cost": test.outputCost,
				},
			}

			result := CalculateUsageCost(10, 4, rawData, "openrouter", nil)

			require.Nil(t, result.InputCost)
			require.Nil(t, result.OutputCost)

			assertCostNear(t, "TotalCost", result.TotalCost, 0.00014)
			require.Equal(t, CostSourceOpenRouterCredits, result.Source)
		})
	}
}

func TestCalculateUsageCost_OpenRouterFallsBackToModelPricingWithoutCredits(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.0),
		OutputPerMtok: new(2.0),
	}

	result := CalculateUsageCost(1_000_000, 500_000, nil, "openrouter", pricing)

	assertCostNear(t, "InputCost", result.InputCost, 1.0)
	assertCostNear(t, "OutputCost", result.OutputCost, 1.0)
	assertCostNear(t, "TotalCost", result.TotalCost, 2.0)
	require.Equal(t, CostSourceModelPricing, result.Source)
}

func TestCalculateUsageCost_XAITicksOverrideStaticPricing(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(100.0),
		OutputPerMtok: new(100.0),
	}
	rawData := map[string]any{
		"cost_in_usd_ticks": 37_756_000,
	}

	result := CalculateUsageCost(10, 4, rawData, "xai", pricing)

	require.Nil(t, result.InputCost)
	require.Nil(t, result.OutputCost)

	assertCostNear(t, "TotalCost", result.TotalCost, 0.0037756)
	require.Equal(t, CostSourceXAITicks, result.Source)
}

func TestCalculateUsageCost_XAITicksAcceptsZeroCost(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.0),
		OutputPerMtok: new(2.0),
	}

	result := CalculateUsageCost(1_000_000, 500_000, map[string]any{"cost_in_usd_ticks": 0}, "xai", pricing)

	assertCostNear(t, "TotalCost", result.TotalCost, 0)
	require.Nil(t, result.InputCost)
	require.Nil(t, result.OutputCost)
	require.Equal(t, CostSourceXAITicks, result.Source)
}

func TestCalculateUsageCost_XAITicksFallBackToModelPricingWhenInvalid(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.0),
		OutputPerMtok: new(2.0),
	}
	tests := []struct {
		name  string
		ticks any
	}{
		{name: "negative", ticks: -1},
		{name: "nan", ticks: math.NaN()},
		{name: "positive infinity", ticks: math.Inf(1)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := CalculateUsageCost(1_000_000, 500_000, map[string]any{"cost_in_usd_ticks": test.ticks}, "xai", pricing)

			assertCostNear(t, "InputCost", result.InputCost, 1.0)
			assertCostNear(t, "OutputCost", result.OutputCost, 1.0)
			assertCostNear(t, "TotalCost", result.TotalCost, 2.0)
			require.Equal(t, CostSourceModelPricing, result.Source)
		})
	}
}

func TestCalculateUsageCost_XAITicksIgnoredForOtherProviders(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.0),
		OutputPerMtok: new(2.0),
	}

	result := CalculateUsageCost(1_000_000, 500_000, map[string]any{"cost_in_usd_ticks": 37_756_000}, "openai", pricing)

	assertCostNear(t, "InputCost", result.InputCost, 1.0)
	assertCostNear(t, "OutputCost", result.OutputCost, 1.0)
	assertCostNear(t, "TotalCost", result.TotalCost, 2.0)
	require.Equal(t, CostSourceModelPricing, result.Source)
}

func TestCalculateGranularCost_InformationalFieldsNoCaveat(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(2.50),
		OutputPerMtok: new(10.0),
	}
	rawData := map[string]any{
		"prompt_text_tokens":                    80_000,
		"prompt_image_tokens":                   20_000,
		"completion_accepted_prediction_tokens": 5_000,
		"completion_rejected_prediction_tokens": 1_000,
	}
	result := CalculateGranularCost(100_000, 50_000, rawData, "openai", pricing)

	require.Empty(t, result.Caveat)

	assertCostNear(t, "InputCost", result.InputCost, 0.25)   // 100k * 2.50/1M
	assertCostNear(t, "OutputCost", result.OutputCost, 0.50) // 50k * 10.0/1M
}

func TestCalculateGranularCost_ReasoningModelNoCaveat(t *testing.T) {
	// Simulates the exact RawData produced by buildRawUsageFromDetails for o3-mini / grok-3-mini
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.10),
		OutputPerMtok: new(4.40),
		// No CachedInputPerMtok or ReasoningOutputPerMtok — base rate covers all
	}
	rawData := map[string]any{
		"prompt_cached_tokens":        0,
		"prompt_text_tokens":          500,
		"completion_reasoning_tokens": 1200,
	}
	result := CalculateGranularCost(500, 2000, rawData, "openai", pricing)

	require.Empty(t, result.Caveat)

	// Input: 500 * 1.10/1M = 0.00055
	assertCostNear(t, "InputCost", result.InputCost, 0.00055)
	// Output: 2000 * 4.40/1M = 0.0088
	assertCostNear(t, "OutputCost", result.OutputCost, 0.0088)
}

func TestCalculateGranularCost_InputOnlyPricing(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok: new(3.0),
		// OutputPerMtok is nil — no output pricing
	}
	result := CalculateGranularCost(1_000_000, 500_000, nil, "openai", pricing)

	assertCostNear(t, "InputCost", result.InputCost, 3.0)
	require.Nil(t, result.OutputCost)

	// TotalCost should still be set (input-only)
	assertCostNear(t, "TotalCost", result.TotalCost, 3.0)
}

func TestCalculateGranularCost_OutputOnlyPricing(t *testing.T) {
	pricing := &core.ModelPricing{
		// InputPerMtok is nil — no input pricing
		OutputPerMtok: new(15.0),
	}
	result := CalculateGranularCost(1_000_000, 500_000, nil, "openai", pricing)

	require.Nil(t, result.InputCost)

	assertCostNear(t, "OutputCost", result.OutputCost, 7.5)
	// TotalCost should still be set (output-only)
	assertCostNear(t, "TotalCost", result.TotalCost, 7.5)
}

// TestCalculateGranularCost_OpenAICompatibleProvidersDefaultMappings is a
// regression test for issue #435. Providers that speak the OpenAI usage schema
// but are not explicitly listed in providerMappings (xiaomi, deepseek, zai,
// minimax, bailian, oracle, azure, sglang, vllm, llmd, ollama, opencode_go) must
// still apply
// the cached-input discount instead of billing cached tokens at the full input
// rate. Previously these providers produced a much higher cost than "openai"
// for the same response, over-charging cache-heavy workloads.
func TestCalculateGranularCost_OpenAICompatibleProvidersDefaultMappings(t *testing.T) {
	pricing := &core.ModelPricing{
		Currency:           "USD",
		InputPerMtok:       new(0.435),
		OutputPerMtok:      new(0.87),
		CachedInputPerMtok: new(0.0036),
	}
	// Cache-heavy workload: 1M input (900k cached), 200k output.
	rawData := map[string]any{"prompt_cached_tokens": 900_000}

	want := CalculateGranularCost(1_000_000, 200_000, rawData, "openai", pricing)
	require.NotNil(t, want.TotalCost)

	for _, provider := range []string{
		"xiaomi", "deepseek", "zai", "minimax", "bailian",
		"oracle", "azure", "sglang", "vllm", "llmd", "ollama", "opencode_go",
	} {
		got := CalculateGranularCost(1_000_000, 200_000, rawData, provider, pricing)
		assertCostNear(t, provider+" InputCost", got.InputCost, *want.InputCost)
		assertCostNear(t, provider+" OutputCost", got.OutputCost, *want.OutputCost)
		assertCostNear(t, provider+" TotalCost", got.TotalCost, *want.TotalCost)
		require.Empty(t, got.Caveat, "%s: expected no caveat, got %q", provider, got.Caveat)
	}
}

// TestCalculateGranularCost_AnthropicUsageOnHostingProviders covers bedrock
// (Converse), vertex (api_mode: anthropic) and opencode_go (/messages models).
// Their adapters report Anthropic's usage shape: cache reads and writes are
// counted beside the input tokens, so each needs its own rate on top of the
// base input cost. Previously these rows fell back to the OpenAI mappings and
// the cache tokens were priced at $0. Their other models, every other provider
// type, and rows without the Anthropic cache keys must keep their cost.
func TestCalculateGranularCost_AnthropicUsageOnHostingProviders(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:       new(3.0),
		CachedInputPerMtok: new(0.30),
		CacheWritePerMtok:  new(3.75),
	}
	const unmapped = "unmapped token field: cache_creation_input_tokens; unmapped token field: cache_read_input_tokens"
	readAndWrite := map[string]any{
		"cache_read_input_tokens":     1_000_000,
		"cache_creation_input_tokens": 1_000_000,
	}

	tests := []struct {
		name       string
		provider   string
		rawData    map[string]any
		wantCost   float64
		wantCaveat string
	}{
		// 1M input * 3.0 + 1M cache read * 0.30 + 1M cache write * 3.75.
		{name: "anthropic is the reference", provider: "anthropic", rawData: readAndWrite, wantCost: 7.05},
		{name: "vertex", provider: "vertex", rawData: readAndWrite, wantCost: 7.05},
		{name: "opencode_go", provider: "opencode_go", rawData: readAndWrite, wantCost: 7.05},
		{name: "bedrock stream", provider: "bedrock", rawData: readAndWrite, wantCost: 7.05},
		{
			// Non-streaming Converse responses repeat the write count under
			// Bedrock's own name; it is one count, charged once.
			name:     "bedrock with its legacy write key",
			provider: "bedrock",
			rawData: map[string]any{
				"cache_read_input_tokens":     1_000_000,
				"cache_creation_input_tokens": 1_000_000,
				"cache_write_input_tokens":    1_000_000,
			},
			wantCost: 7.05,
		},
		{name: "bedrock legacy write key alone", provider: "bedrock", rawData: map[string]any{"cache_write_input_tokens": 1_000_000}, wantCost: 6.75},
		{
			// The Responses surface also reports the read in the OpenAI shape.
			name:     "vertex read reported under both names",
			provider: "vertex",
			rawData:  map[string]any{"cache_read_input_tokens": 1_000_000, "prompt_cached_tokens": 1_000_000},
			wantCost: 3.30,
		},

		// Unchanged: OpenAI-shaped usage on the same types, where the cached
		// tokens are part of the input tokens.
		{name: "bedrock without cache usage", provider: "bedrock", wantCost: 3.0},
		{name: "bedrock with zero cache counts", provider: "bedrock", rawData: map[string]any{"cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}, wantCost: 3.0},
		{name: "vertex OpenAI-shaped cache read", provider: "vertex", rawData: map[string]any{"prompt_cached_tokens": 1_000_000}, wantCost: 0.30},
		{name: "opencode_go OpenAI-shaped cache read", provider: "opencode_go", rawData: map[string]any{"prompt_cached_tokens": 1_000_000}, wantCost: 0.30},

		// Unchanged: other types are not known to count cache tokens beside
		// the input, so the Anthropic keys alone do not re-price them.
		{name: "openai", provider: "openai", rawData: readAndWrite, wantCost: 3.0, wantCaveat: unmapped},
		{name: "unlisted OpenAI-compatible type", provider: "azure", rawData: readAndWrite, wantCost: 3.0, wantCaveat: unmapped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CalculateGranularCost(1_000_000, 0, tt.rawData, tt.provider, pricing)
			assertCostNear(t, "InputCost", got.InputCost, tt.wantCost)
			assertCostNear(t, "TotalCost", got.TotalCost, tt.wantCost)
			require.Equal(t, tt.wantCaveat, got.Caveat)
		})
	}
}

// TestCalculateGranularCost_DeepSeekTopLevelCacheFields is a regression test for
// issue #435. DeepSeek does not use the nested prompt_tokens_details.cached_tokens
// field; it reports top-level prompt_cache_hit_tokens / prompt_cache_miss_tokens,
// where prompt_tokens == hit + miss. The cache-hit portion must be priced at the
// cached-input rate, the miss portion is informational, and neither should raise
// an "unmapped token field" caveat.
func TestCalculateGranularCost_DeepSeekTopLevelCacheFields(t *testing.T) {
	pricing := &core.ModelPricing{
		Currency:           "USD",
		InputPerMtok:       new(0.21),
		OutputPerMtok:      new(0.79),
		CachedInputPerMtok: new(0.021), // DeepSeek cache-hit ≈ 0.1x input
	}
	// prompt_tokens = 1_000_000 = 900k hit + 100k miss; 200k output.
	rawData := map[string]any{
		"prompt_cache_hit_tokens":  900_000,
		"prompt_cache_miss_tokens": 100_000,
	}
	result := CalculateGranularCost(1_000_000, 200_000, rawData, "deepseek", pricing)

	// Input: 1M * 0.21/1M + 900k * (0.021-0.21)/1M = 0.21 - 0.1701 = 0.0399
	assertCostNear(t, "InputCost", result.InputCost, 0.0399)
	// Output: 200k * 0.79/1M = 0.158
	assertCostNear(t, "OutputCost", result.OutputCost, 0.158)
	assertCostNear(t, "TotalCost", result.TotalCost, 0.1979)
	require.Empty(t, result.Caveat)
}

func assertCostNear(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	require.NotNil(t, got, "%s is nil, want %f", name, want)
	require.InDelta(t, want, *got, 1e-9, "%s", name)
}

// --- Eden AI exact request cost ---

// Eden AI is a multi-provider gateway that reports the exact USD charge for
// each request. That figure is authoritative — it already reflects Eden's
// upstream repricing and any account discount — so it must win over any rate
// card GoModel happens to hold for the model.
func TestCalculateUsageCost_EdenAICostOverridesStaticPricing(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(100.0),
		OutputPerMtok: new(100.0),
	}

	result := CalculateUsageCost(1170, 99, map[string]any{"cost": 0.0002349}, "edenai", pricing)

	assertCostNear(t, "TotalCost", result.TotalCost, 0.0002349)
	require.Equal(t, CostSourceEdenAICost, result.Source)
	// Eden reports no input/output split, so only the total is claimed rather
	// than inventing a division of it.
	require.Nil(t, result.InputCost, "Eden reports no split")
	require.Nil(t, result.OutputCost, "Eden reports no split")
}

func TestCalculateUsageCost_EdenAIAcceptsZeroCost(t *testing.T) {
	result := CalculateUsageCost(10, 4, map[string]any{"cost": 0.0}, "edenai", nil)

	assertCostNear(t, "TotalCost", result.TotalCost, 0)
	require.Equal(t, CostSourceEdenAICost, result.Source)
}

// TrustedRouter lists a routing preset at the lowest price it can route to and
// reports what the request was charged in usage.cost_microdollars, so the
// reported charge wins over the catalog rate. Without it the catalog prices
// the request, and uncached_input_tokens raises no caveat.
func TestCalculateUsageCost_TrustedRouterCostMicrodollars(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(0.05),
		OutputPerMtok: new(0.05),
	}

	reported := CalculateUsageCost(32, 8, map[string]any{"cost_microdollars": 32.0, "uncached_input_tokens": 32}, "trustedrouter", pricing)
	assertCostNear(t, "TotalCost", reported.TotalCost, 0.000032)
	require.Equal(t, CostSourceTrustedRouterCost, reported.Source)
	require.Empty(t, reported.Caveat)

	for name, rawData := range map[string]map[string]any{
		"absent":   {"uncached_input_tokens": 32},
		"negative": {"cost_microdollars": -1.0, "uncached_input_tokens": 32},
	} {
		priced := CalculateUsageCost(32, 8, rawData, "trustedrouter", pricing)
		assertCostNear(t, name+" TotalCost", priced.TotalCost, 0.000002)
		require.Equal(t, CostSourceModelPricing, priced.Source, name)
		require.Empty(t, priced.Caveat, name)
	}

	other := CalculateUsageCost(32, 8, map[string]any{"cost_microdollars": 32.0}, "openai", pricing)
	require.Equal(t, CostSourceModelPricing, other.Source, "another provider's member of that name is not a cost")
}

// Without a usable cost the request must fall back to the ordinary token math
// rather than recording nothing or a corrupt figure.
func TestCalculateUsageCost_EdenAIFallsBackToModelPricingWhenCostUnusable(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.0),
		OutputPerMtok: new(2.0),
	}

	tests := []struct {
		name    string
		rawData map[string]any
	}{
		{name: "absent", rawData: map[string]any{}},
		{name: "nil raw data", rawData: nil},
		{name: "negative", rawData: map[string]any{"cost": -0.5}},
		{name: "not a number", rawData: map[string]any{"cost": "free"}},
		{name: "NaN", rawData: map[string]any{"cost": math.NaN()}},
		{name: "positive infinity", rawData: map[string]any{"cost": math.Inf(1)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CalculateUsageCost(1_000_000, 500_000, tt.rawData, "edenai", pricing)

			assertCostNear(t, "InputCost", result.InputCost, 1.0)
			assertCostNear(t, "OutputCost", result.OutputCost, 1.0)
			assertCostNear(t, "TotalCost", result.TotalCost, 2.0)
			require.Equal(t, CostSourceModelPricing, result.Source)
		})
	}
}

// The Eden reading is provider-gated like OpenRouter's and xAI's: a "cost"
// member from any other provider keeps its existing meaning.
func TestCalculateUsageCost_EdenAICostIgnoredForOtherProviders(t *testing.T) {
	pricing := &core.ModelPricing{
		InputPerMtok:  new(1.0),
		OutputPerMtok: new(2.0),
	}

	result := CalculateUsageCost(1_000_000, 500_000, map[string]any{"cost": 0.0002349}, "openai", pricing)

	assertCostNear(t, "TotalCost", result.TotalCost, 2.0)
	require.Equal(t, CostSourceModelPricing, result.Source)
}

// With no pricing and no usable cost the entry stays uncosted rather than
// recording a fabricated zero.
func TestCalculateUsageCost_EdenAIWithoutCostOrPricingRecordsNothing(t *testing.T) {
	result := CalculateUsageCost(10, 4, map[string]any{}, "edenai", nil)

	require.Nil(t, result.TotalCost)
	require.Empty(t, result.Source)
}
