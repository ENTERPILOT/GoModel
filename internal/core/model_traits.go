package core

import (
	"context"
	"math/bits"
	"slices"
	"strconv"
	"strings"
)

// ThinkingMode describes how a model handles reasoning when effort is omitted or "none".
type ThinkingMode uint8

const (
	ThinkingUnknown ThinkingMode = iota
	ThinkingUnsupported
	ThinkingOnDemand
	ThinkingDefaultOn
	ThinkingAlwaysOn
)

// ThinkingStyle describes the wire shape a model's reasoning control takes.
type ThinkingStyle uint8

const (
	ThinkingStyleUnknown ThinkingStyle = iota
	ThinkingStyleEffort
	ThinkingStyleAdaptive
	ThinkingStyleBudget
	ThinkingStyleLevel
	ThinkingStyleSplit
)

// SamplingPolicy describes when temperature and top_p are accepted.
type SamplingPolicy uint8

const (
	SamplingFull SamplingPolicy = iota
	SamplingWhenReasoningOff
	SamplingNone
	SamplingExclusiveTempTopP
)

// StopSequencePolicy describes how a model handles stop sequences.
type StopSequencePolicy uint8

const (
	StopSequencesSupported StopSequencePolicy = iota
	StopSequencesEmulated
	StopSequencesUnsupported
)

// TraitFlags packs boolean runtime model traits into a compact bitmask.
type TraitFlags uint32

const (
	TraitKnownModel TraitFlags = 1 << iota
	TraitForcedToolChoiceRejected
	TraitChatToolsRequireNoReasoning
	TraitUsesMaxCompletionTokens
	TraitMidTurnSystemMessages
	TraitReasoningFormatParsed
	TraitExplicitPromptCache
	TraitSupportsResponses
	TraitSupportsMessagesEndpoint
	TraitSupportsOpenAIMantlePath
	TraitSupportsAudioSpeech
	TraitSupportsStructuredOutput
	TraitSupportsPDFInput
	TraitCapabilitiesKnown
)

// EffortBitset encodes accepted reasoning effort values as bits.
type EffortBitset uint16

const (
	EffortBitNone EffortBitset = 1 << iota
	EffortBitMinimal
	EffortBitLow
	EffortBitMedium
	EffortBitHigh
	EffortBitXHigh
	EffortBitMax
	EffortBitOff
	EffortBitDefault
)

var canonicalEffortRanks = [...]string{
	"none",
	"minimal",
	"low",
	"medium",
	"high",
	"xhigh",
	"max",
}

// EffortBit returns the bit for an effort token, or 0 when unrecognized.
func EffortBit(effort string) EffortBitset {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none":
		return EffortBitNone
	case "minimal":
		return EffortBitMinimal
	case "low":
		return EffortBitLow
	case "medium":
		return EffortBitMedium
	case "high":
		return EffortBitHigh
	case "xhigh":
		return EffortBitXHigh
	case "max":
		return EffortBitMax
	case "off":
		return EffortBitOff
	case "default":
		return EffortBitDefault
	default:
		return 0
	}
}

// EffortRankIndex returns 0..6 for the canonical scale ("none".."max"), or -1.
func EffortRankIndex(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "off":
		return 0
	case "minimal":
		return 1
	case "low":
		return 2
	case "medium":
		return 3
	case "high":
		return 4
	case "xhigh":
		return 5
	case "max":
		return 6
	default:
		return -1
	}
}

// EffortBitsetOf builds a bitset from effort strings.
func EffortBitsetOf(efforts ...string) EffortBitset {
	var mask EffortBitset
	for _, e := range efforts {
		mask |= EffortBit(e)
	}
	return mask
}

// Has reports whether bit is present in b.
func (b EffortBitset) Has(bit EffortBitset) bool {
	return b&bit != 0
}

// LowestPositive returns the lowest canonical non-off effort ("minimal".."max")
// in b, or "low" when b has none.
func (b EffortBitset) LowestPositive() string {
	positive := uint16(b) & 0b1111110 // bits 1..6 ("minimal".."max")
	if positive == 0 {
		return "low"
	}
	idx := bits.TrailingZeros16(positive)
	return canonicalEffortRanks[idx]
}

// ModelRuntimeTraits is a precomputed, zero-allocation summary of a model's
// request-adaptation rules, compiled at registry enrichment time from
// ModelMetadata (with centralized ID/family fallback when metadata is absent).
type ModelRuntimeTraits struct {
	Family               string
	OwnedBy              string
	Flags                TraitFlags
	ThinkingMode         ThinkingMode
	ThinkingStyle        ThinkingStyle
	Sampling             SamplingPolicy
	StopSequences        StopSequencePolicy
	AcceptedEfforts      EffortBitset
	DefaultEffortRank    int8
	MaxStopSequences     uint8
	MinThinkingBudget    int32
	PromptCacheMinTokens int32
	MaxOutputTokens      int32
}

// Has reports whether all given flags are set.
func (t ModelRuntimeTraits) Has(flag TraitFlags) bool {
	return t.Flags&flag == flag
}

// ClampEffort maps a requested effort token onto the closest effort the model
// accepts according to its ThinkingMode and AcceptedEfforts.
// keep=false indicates the reasoning parameter should be omitted/dropped.
func (t ModelRuntimeTraits) ClampEffort(effort string) (mapped string, keep bool) {
	trimmed := strings.TrimSpace(effort)
	if trimmed == "" {
		return "", false
	}
	normalized := strings.ToLower(trimmed)

	if t.ThinkingMode == ThinkingUnsupported {
		return "", false
	}

	if normalized == "none" || normalized == "off" {
		switch t.ThinkingMode {
		case ThinkingOnDemand:
			return "", false
		case ThinkingDefaultOn:
			if t.AcceptedEfforts.Has(EffortBitOff) && !t.AcceptedEfforts.Has(EffortBitNone) {
				return "off", true
			}
			return "none", true
		case ThinkingAlwaysOn:
			return t.AcceptedEfforts.LowestPositive(), true
		default:
			if t.AcceptedEfforts == 0 {
				return trimmed, true
			}
			if t.AcceptedEfforts.Has(EffortBitNone) {
				return "none", true
			}
			if t.AcceptedEfforts.Has(EffortBitOff) {
				return "off", true
			}
			return t.AcceptedEfforts.LowestPositive(), true
		}
	}

	if normalized == "default" {
		if t.AcceptedEfforts == 0 || t.AcceptedEfforts.Has(EffortBitDefault) {
			return "default", true
		}
		return "", false
	}

	rank := EffortRankIndex(normalized)
	if rank < 0 {
		// Pass unknown vendor spellings through when accepted efforts are unknown
		// or when the model accepts arbitrary effort tokens; drop on strict binary Qwen.
		if t.AcceptedEfforts != 0 && t.AcceptedEfforts&0b1111110 == 0 {
			return "", false
		}
		return trimmed, true
	}

	if t.AcceptedEfforts == 0 {
		return normalized, true
	}
	bit := EffortBitset(1 << uint(rank))
	if t.AcceptedEfforts.Has(bit) {
		return canonicalEffortRanks[rank], true
	}

	// Binary on/off models (e.g. Groq Qwen3 < 3.8: {"none", "default"})
	if t.AcceptedEfforts&0b1111110 == 0 && t.AcceptedEfforts.Has(EffortBitDefault) {
		return "default", true
	}

	// Claude 4.6 and Gemini 3/4 (except Hydrogen) accept "max" but reject
	// "xhigh": downgrade "xhigh" to "high" rather than escalating to "max".
	if normalized == "xhigh" &&
		(t.Family == "claude" || t.Family == "gemini" || t.ThinkingStyle == ThinkingStyleLevel || t.ThinkingStyle == ThinkingStyleAdaptive) &&
		t.AcceptedEfforts.Has(EffortBitHigh) {
		return "high", true
	}

	// Search upward first (e.g. "minimal" -> "low", GLM-5.3 "medium" -> "high", DeepSeek "low" -> "high").
	for r := rank + 1; r < len(canonicalEffortRanks); r++ {
		if t.AcceptedEfforts.Has(EffortBitset(1 << uint(r))) {
			return canonicalEffortRanks[r], true
		}
	}
	// Otherwise clamp downward to the highest supported positive effort (e.g. "max" -> "xhigh" or "high").
	for r := rank - 1; r >= 1; r-- {
		if t.AcceptedEfforts.Has(EffortBitset(1 << uint(r))) {
			return canonicalEffortRanks[r], true
		}
	}
	return normalized, true
}

type modelRuntimeContextKey struct{}

type modelRuntimeValue struct {
	metadata *ModelMetadata
	traits   ModelRuntimeTraits
	hasTrait bool
}

// WithModelRuntime attaches resolved ModelMetadata and precomputed
// ModelRuntimeTraits to ctx for O(1) zero-lock reads in downstream adapters.
func WithModelRuntime(ctx context.Context, meta *ModelMetadata, traits ModelRuntimeTraits) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, modelRuntimeContextKey{}, modelRuntimeValue{
		metadata: meta,
		traits:   traits,
		hasTrait: true,
	})
}

// WithModelMetadata attaches ModelMetadata to ctx and compiles its runtime traits.
func WithModelMetadata(ctx context.Context, providerType, modelID string, meta *ModelMetadata) context.Context {
	return WithModelRuntime(ctx, meta, CompileModelRuntimeTraits(providerType, modelID, meta))
}

// ModelMetadataFromContext returns the resolved ModelMetadata attached to ctx, or nil.
func ModelMetadataFromContext(ctx context.Context) *ModelMetadata {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(modelRuntimeContextKey{}).(modelRuntimeValue)
	return v.metadata
}

// ModelTraitsFromContext returns precomputed traits from ctx when present.
func ModelTraitsFromContext(ctx context.Context) (ModelRuntimeTraits, bool) {
	if ctx == nil {
		return ModelRuntimeTraits{}, false
	}
	v, ok := ctx.Value(modelRuntimeContextKey{}).(modelRuntimeValue)
	if !ok || !v.hasTrait {
		return ModelRuntimeTraits{}, false
	}
	return v.traits, true
}

// ResolveModelTraits returns the precomputed ModelRuntimeTraits from ctx when
// available (matching modelID or routed through the gateway), or compiles them
// on demand for direct provider calls (such as standalone unit tests).
func ResolveModelTraits(ctx context.Context, providerType, modelID string) ModelRuntimeTraits {
	if traits, ok := ModelTraitsFromContext(ctx); ok {
		return traits
	}
	return CompileModelRuntimeTraits(providerType, modelID, ModelMetadataFromContext(ctx))
}

// CompileModelRuntimeTraits builds ModelRuntimeTraits by seeding centralized
// family/ID fallback rules and layering explicit ModelMetadata (from models.json
// and config.yaml overrides) on top.
func CompileModelRuntimeTraits(providerType, modelID string, meta *ModelMetadata) ModelRuntimeTraits {
	var explicitFamily, explicitOwner string
	if meta != nil {
		explicitFamily = strings.ToLower(strings.TrimSpace(meta.Family))
		explicitOwner = strings.ToLower(strings.TrimSpace(meta.OwnedBy))
	}

	traits := inferFallbackTraits(providerType, modelID, explicitFamily, explicitOwner)
	if meta == nil {
		return traits
	}

	traits.Flags |= TraitKnownModel
	if explicitFamily != "" {
		traits.Family = explicitFamily
	}
	if explicitOwner != "" {
		traits.OwnedBy = explicitOwner
	}
	if meta.MaxOutputTokens != nil && *meta.MaxOutputTokens > 0 {
		traits.MaxOutputTokens = int32(*meta.MaxOutputTokens) //nolint:gosec // bounded token count
	}

	for _, mode := range meta.Modes {
		switch mode {
		case "responses":
			traits.Flags |= TraitSupportsResponses
		case "audio_speech":
			traits.Flags |= TraitSupportsAudioSpeech
		}
	}
	for _, ep := range meta.Endpoints {
		switch strings.TrimSpace(ep) {
		case "/v1/responses", "/responses":
			traits.Flags |= TraitSupportsResponses
		case "/v1/messages", "/messages", "/provider/v1/messages":
			traits.Flags |= TraitSupportsMessagesEndpoint
		case "/openai/v1", "/openai/v1/chat/completions", "/openai/v1/responses":
			traits.Flags |= TraitSupportsOpenAIMantlePath
		case "/v1/audio/speech", "/audio/speech":
			traits.Flags |= TraitSupportsAudioSpeech
		}
	}

	if len(meta.Capabilities) > 0 {
		traits.Flags |= TraitCapabilitiesKnown
		if meta.Capabilities["structured_output"] || meta.Capabilities["response_schema"] {
			traits.Flags |= TraitSupportsStructuredOutput
		} else {
			traits.Flags &^= TraitSupportsStructuredOutput
		}
		if meta.Capabilities["pdf_input"] {
			traits.Flags |= TraitSupportsPDFInput
		} else {
			traits.Flags &^= TraitSupportsPDFInput
		}
		// When the catalog knows a model's capabilities and omits reasoning
		// (unless Behavior explicitly configures thinking_mode), mark thinking unsupported
		// if no behavior block or fallback claimed a reasoning mode.
		if hasReas, explicit := meta.Capabilities["reasoning"]; explicit && !hasReas &&
			(meta.Behavior == nil || meta.Behavior.ThinkingMode == "") {
			traits.ThinkingMode = ThinkingUnsupported
		}
	}

	if b := meta.Behavior; b != nil {
		applyBehaviorToTraits(&traits, b)
	}

	return traits
}

func applyBehaviorToTraits(traits *ModelRuntimeTraits, b *ModelBehavior) {
	switch strings.ToLower(strings.TrimSpace(b.ThinkingMode)) {
	case "unsupported":
		traits.ThinkingMode = ThinkingUnsupported
	case "on_demand":
		traits.ThinkingMode = ThinkingOnDemand
	case "default_on":
		traits.ThinkingMode = ThinkingDefaultOn
	case "always_on":
		traits.ThinkingMode = ThinkingAlwaysOn
	}

	switch strings.ToLower(strings.TrimSpace(b.ThinkingStyle)) {
	case "effort":
		traits.ThinkingStyle = ThinkingStyleEffort
	case "adaptive":
		traits.ThinkingStyle = ThinkingStyleAdaptive
	case "budget":
		traits.ThinkingStyle = ThinkingStyleBudget
	case "level":
		traits.ThinkingStyle = ThinkingStyleLevel
	case "split":
		traits.ThinkingStyle = ThinkingStyleSplit
	}

	if len(b.ReasoningEfforts) > 0 {
		traits.AcceptedEfforts = EffortBitsetOf(b.ReasoningEfforts...)
	}
	if b.DefaultReasoningEffort != "" {
		if r := EffortRankIndex(b.DefaultReasoningEffort); r >= 0 {
			traits.DefaultEffortRank = int8(r) //nolint:gosec // 0..6
		}
	}
	if b.MinThinkingBudget != nil && *b.MinThinkingBudget >= 0 {
		traits.MinThinkingBudget = int32(*b.MinThinkingBudget) //nolint:gosec // bounded budget
	}

	switch strings.ToLower(strings.TrimSpace(b.Sampling)) {
	case "full":
		traits.Sampling = SamplingFull
	case "when_reasoning_off":
		traits.Sampling = SamplingWhenReasoningOff
	case "none":
		traits.Sampling = SamplingNone
	case "exclusive_temp_top_p":
		traits.Sampling = SamplingExclusiveTempTopP
	}

	switch strings.ToLower(strings.TrimSpace(b.StopSequences)) {
	case "supported":
		traits.StopSequences = StopSequencesSupported
	case "emulated":
		traits.StopSequences = StopSequencesEmulated
	case "unsupported":
		traits.StopSequences = StopSequencesUnsupported
	}
	if b.MaxStopSequences != nil && *b.MaxStopSequences >= 0 {
		traits.MaxStopSequences = uint8(min(*b.MaxStopSequences, 255)) //nolint:gosec // clamped 0..255
	}

	setFlagPtr(&traits.Flags, TraitForcedToolChoiceRejected, b.ForcedToolChoice, false)
	setFlagPtr(&traits.Flags, TraitChatToolsRequireNoReasoning, b.ChatToolsRequireNoReasoning, true)
	setFlagPtr(&traits.Flags, TraitUsesMaxCompletionTokens, b.UsesMaxCompletionTokens, true)
	setFlagPtr(&traits.Flags, TraitMidTurnSystemMessages, b.MidTurnSystemMessages, true)
	setFlagPtr(&traits.Flags, TraitReasoningFormatParsed, b.ReasoningFormatParsed, true)
	setFlagPtr(&traits.Flags, TraitExplicitPromptCache, b.ExplicitPromptCache, true)

	if b.PromptCacheMinTokens != nil && *b.PromptCacheMinTokens >= 0 {
		traits.PromptCacheMinTokens = int32(*b.PromptCacheMinTokens) //nolint:gosec // bounded token count
	}
}

func setFlagPtr(flags *TraitFlags, flag TraitFlags, ptr *bool, setWhen bool) {
	if ptr == nil {
		return
	}
	if *ptr == setWhen {
		*flags |= flag
	} else {
		*flags &^= flag
	}
}

var traitSeparatorReplacer = strings.NewReplacer(".", "-", "_", "-")

// BareModelID strips any leading provider/publisher prefix ("openai/gpt-5",
// "models/gemini-2.5-pro", "us.anthropic.claude-opus-4-6-v1:0") to expose the
// underlying model name in lower case.
func BareModelID(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(m, "/models/"); idx >= 0 {
		m = m[idx+len("/models/"):]
	} else if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}
	if _, after, ok := strings.Cut(m, "anthropic."); ok && strings.HasPrefix(after, "claude-") {
		return after
	}
	return m
}

func inferFamilyFromBare(bare string) (family, owner string) {
	switch {
	case strings.HasPrefix(bare, "claude"):
		return "claude", "anthropic"
	case strings.HasPrefix(bare, "gpt-oss"):
		return "gpt-oss", "openai"
	case strings.HasPrefix(bare, "gpt-image"), strings.HasPrefix(bare, "dall-e"):
		return "gpt-image", "openai"
	case strings.HasPrefix(bare, "tts-") || strings.Contains(bare, "-tts"):
		return "tts", "openai"
	case len(bare) >= 2 && bare[0] == 'o' && bare[1] >= '0' && bare[1] <= '9':
		return "o-series", "openai"
	case strings.HasPrefix(bare, "gpt-"), strings.HasPrefix(bare, "chatgpt-"):
		return "gpt", "openai"
	case strings.HasPrefix(bare, "gemini-"):
		return "gemini", "gemini"
	case strings.HasPrefix(bare, "gemma-"):
		return "gemma", "gemini"
	case strings.HasPrefix(bare, "imagen-"):
		return "imagen", "gemini"
	case strings.HasPrefix(bare, "veo-"):
		return "veo", "gemini"
	case strings.HasPrefix(bare, "qwen"), strings.HasPrefix(bare, "qwq"):
		return "qwen", ""
	case strings.HasPrefix(bare, "kimi"):
		return "kimi", "kimicode"
	case strings.HasPrefix(bare, "deepseek"):
		return "deepseek", "deepseek"
	case strings.HasPrefix(bare, "glm"):
		return "glm", "zai"
	case strings.HasPrefix(bare, "minimax"):
		return "minimax", "minimax"
	case strings.HasPrefix(bare, "grok"):
		return "grok", "xai"
	case strings.HasPrefix(bare, "command"):
		return "command", "cohere"
	case strings.HasPrefix(bare, "mimo"):
		return "mimo", "xiaomi"
	case strings.Contains(bare, "nova"):
		return "nova", "bedrock"
	default:
		return "", ""
	}
}

func inferFallbackTraits(providerType, modelID, explicitFamily, explicitOwner string) ModelRuntimeTraits {
	pt := strings.ToLower(strings.TrimSpace(providerType))
	rawLower := strings.ToLower(strings.TrimSpace(modelID))
	bare := BareModelID(rawLower)
	folded := traitSeparatorReplacer.Replace(bare)

	family, owner := inferFamilyFromBare(bare)
	if explicitFamily != "" {
		family = explicitFamily
	}
	if explicitOwner != "" {
		owner = explicitOwner
	}

	traits := ModelRuntimeTraits{
		Family:            family,
		OwnedBy:           owner,
		DefaultEffortRank: -1,
	}

	// Bedrock Mantle /openai/v1 route heuristic fallback
	if strings.HasPrefix(rawLower, "openai.gpt-5.") ||
		strings.HasPrefix(rawLower, "google.gemma-4-") ||
		strings.HasPrefix(rawLower, "xai.grok-4.3") {
		traits.Flags |= TraitSupportsOpenAIMantlePath
	}

	// Provider-wide stop sequence caps & default cache minimums
	switch pt {
	case "openai", "bedrock-mantle":
		traits.PromptCacheMinTokens = 1024
		traits.MaxStopSequences = 4
	case "azure":
		traits.MaxStopSequences = 4
	case "groq":
		traits.MaxStopSequences = 4
	case "gemini":
		traits.PromptCacheMinTokens = 4096
		traits.MaxStopSequences = 5
	case "cohere":
		traits.MaxStopSequences = 5
	case "anthropic":
		traits.PromptCacheMinTokens = 1024
	}

	switch family {
	case "claude":
		compileClaudeFallback(&traits, pt, folded)
	case "o-series":
		traits.Flags |= TraitSupportsResponses | TraitUsesMaxCompletionTokens
		traits.PromptCacheMinTokens = 1024
		traits.ThinkingMode = ThinkingAlwaysOn
		traits.ThinkingStyle = ThinkingStyleEffort
		traits.AcceptedEfforts = EffortBitsetOf("low", "medium", "high")
		traits.DefaultEffortRank = 3
		traits.Sampling = SamplingWhenReasoningOff
		traits.StopSequences = StopSequencesEmulated
	case "gpt":
		compileGPTFallback(&traits, bare, folded)
	case "gpt-oss":
		traits.ThinkingMode = ThinkingAlwaysOn
		traits.ThinkingStyle = ThinkingStyleEffort
		traits.AcceptedEfforts = EffortBitsetOf("low", "medium", "high")
		traits.DefaultEffortRank = 3
		if pt == "groq" {
			traits.Flags |= TraitReasoningFormatParsed
		}
	case "tts":
		traits.Flags |= TraitSupportsAudioSpeech
	case "gemma":
		traits.ThinkingMode = ThinkingUnsupported
		traits.MaxStopSequences = 5
	case "gemini":
		compileGeminiFallback(&traits, bare)
	case "grok":
		compileGrokFallback(&traits, bare)
	case "glm":
		if bare == "glm-5.3" || strings.HasPrefix(bare, "glm-5.3-") {
			traits.ThinkingMode = ThinkingAlwaysOn
			traits.ThinkingStyle = ThinkingStyleEffort
			traits.AcceptedEfforts = EffortBitsetOf("low", "high", "max")
			traits.DefaultEffortRank = 6
		}
	case "deepseek":
		if pt == "deepseek" {
			traits.ThinkingMode = ThinkingDefaultOn
			traits.ThinkingStyle = ThinkingStyleEffort
			traits.AcceptedEfforts = EffortBitsetOf("none", "high", "max")
			traits.DefaultEffortRank = 4
		}
	case "command":
		traits.MaxStopSequences = 5
		if strings.Contains(bare, "command-a-reasoning") || strings.Contains(bare, "command-a-plus") {
			traits.ThinkingMode = ThinkingDefaultOn
			traits.ThinkingStyle = ThinkingStyleBudget
			traits.DefaultEffortRank = 4
		} else {
			traits.ThinkingMode = ThinkingUnsupported
		}
	case "minimax":
		switch bare {
		case "minimax-m2", "minimax-m2.5", "minimax-m2.5-highspeed",
			"minimax-m2.7", "minimax-m2.7-highspeed", "minimax-m3", "minimax-m4":
			traits.ThinkingMode = ThinkingDefaultOn
			traits.ThinkingStyle = ThinkingStyleSplit
		default:
			traits.ThinkingMode = ThinkingUnsupported
		}
	case "qwen":
		if pt == "opencode_go" && bare == "qwen3.7-max" {
			traits.Flags |= TraitSupportsMessagesEndpoint
		}
		if strings.Contains(bare, "qwen3") {
			traits.ThinkingMode = ThinkingDefaultOn
			traits.ThinkingStyle = ThinkingStyleEffort
			traits.DefaultEffortRank = 3
			if pt == "groq" {
				traits.Flags |= TraitReasoningFormatParsed
				if parseAfterPrefixInt(bare, "qwen3.") >= 8 {
					traits.AcceptedEfforts = EffortBitsetOf("none", "low", "medium", "high", "default")
				} else {
					traits.AcceptedEfforts = EffortBitsetOf("none", "default")
				}
			}
		} else if pt == "groq" {
			traits.ThinkingMode = ThinkingUnsupported
		}
	case "nova":
		if pt == "bedrock" {
			traits.PromptCacheMinTokens = 1536
		}
	default:
		switch pt {
		case "groq", "cohere", "minimax":
			traits.ThinkingMode = ThinkingUnsupported
		case "gemini":
			traits.ThinkingMode = ThinkingAlwaysOn
			traits.ThinkingStyle = ThinkingStyleLevel
			traits.DefaultEffortRank = 4
			traits.AcceptedEfforts = EffortBitMinimal | EffortBitLow | EffortBitMedium | EffortBitHigh | EffortBitMax
		}
	}

	if pt == "commandcode" && strings.HasPrefix(bare, "claude-") {
		traits.Flags |= TraitSupportsMessagesEndpoint
	}

	return traits
}

var (
	claudeAdaptivePrefixes = []string{
		"claude-fable-5", "claude-mythos-5", "claude-opus-5", "claude-sonnet-5",
		"claude-haiku-5-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "claude-sonnet-4-6",
	}
	claudeSamplingRejectedPrefixes = []string{
		"claude-fable-5", "claude-mythos-5", "claude-opus-5", "claude-sonnet-5",
		"claude-haiku-5-5", "claude-opus-4-8", "claude-opus-4-7",
	}
	claudeForcedToolRejectedPrefixes = []string{
		"claude-fable-5-1", "claude-fable-5-2", "claude-mythos-5-1", "claude-mythos-5-2",
		"claude-opus-5-5", "claude-sonnet-5-5",
	}
	claudeDefaultThinkingPrefixes  = []string{"claude-opus-5", "claude-sonnet-5", "claude-haiku-5-5"}
	claudeDisabledRejectedPrefixes = []string{"claude-opus-5-5", "claude-sonnet-5-5"}
	claudeAlwaysThinkingPrefixes   = []string{"claude-fable-5", "claude-mythos-5", "claude-opus-5-5"}
	claudeXHighRejectedPrefixes    = []string{"claude-opus-4-6", "claude-sonnet-4-6"}
	claudeMidTurnSystemPrefixes    = []string{
		"claude-fable-5", "claude-mythos-5", "claude-opus-4-8",
		"claude-opus-5", "claude-sonnet-5", "claude-haiku-5-5",
	}
)

func matchesDashPrefix(model string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if model == prefix || strings.HasPrefix(model, prefix+"-") {
			return true
		}
	}
	return false
}

func compileClaudeFallback(traits *ModelRuntimeTraits, pt, folded string) {
	switch pt {
	case "bedrock":
		if strings.Contains(folded, "haiku-4-5") || strings.Contains(folded, "sonnet-4-5") ||
			strings.Contains(folded, "opus-4-5") || strings.Contains(folded, "opus-4-6") {
			traits.PromptCacheMinTokens = 4096
		} else {
			traits.PromptCacheMinTokens = 1024
		}
	default:
		switch {
		case strings.Contains(folded, "fable-5") || strings.Contains(folded, "mythos-5"):
			traits.PromptCacheMinTokens = 512
		case strings.Contains(folded, "mythos-preview") || strings.Contains(folded, "opus-4-7"):
			traits.PromptCacheMinTokens = 2048
		case strings.Contains(folded, "haiku-4-5") || strings.Contains(folded, "opus-4-5") || strings.Contains(folded, "opus-4-6"):
			traits.PromptCacheMinTokens = 4096
		case strings.Contains(folded, "haiku"):
			traits.PromptCacheMinTokens = 2048
		default:
			traits.PromptCacheMinTokens = 1024
		}
	}

	if matchesDashPrefix(folded, claudeSamplingRejectedPrefixes) {
		traits.Sampling = SamplingNone
	} else {
		traits.Sampling = SamplingExclusiveTempTopP
	}
	if matchesDashPrefix(folded, claudeForcedToolRejectedPrefixes) {
		traits.Flags |= TraitForcedToolChoiceRejected
	}
	for _, p := range claudeMidTurnSystemPrefixes {
		if strings.HasPrefix(folded, p) {
			traits.Flags |= TraitMidTurnSystemMessages
			break
		}
	}

	if matchesDashPrefix(folded, claudeAdaptivePrefixes) {
		traits.ThinkingStyle = ThinkingStyleAdaptive
		switch {
		case matchesDashPrefix(folded, claudeAlwaysThinkingPrefixes):
			traits.ThinkingMode = ThinkingAlwaysOn
			traits.DefaultEffortRank = 4
		case matchesDashPrefix(folded, claudeDefaultThinkingPrefixes) && !matchesDashPrefix(folded, claudeDisabledRejectedPrefixes):
			traits.ThinkingMode = ThinkingDefaultOn
			traits.DefaultEffortRank = 4
		default:
			traits.ThinkingMode = ThinkingOnDemand
		}
		if matchesDashPrefix(folded, claudeXHighRejectedPrefixes) {
			traits.AcceptedEfforts = EffortBitsetOf("low", "medium", "high", "max")
		} else {
			traits.AcceptedEfforts = EffortBitsetOf("low", "medium", "high", "xhigh", "max")
		}
	} else {
		traits.ThinkingMode = ThinkingOnDemand
		traits.ThinkingStyle = ThinkingStyleBudget
		traits.MinThinkingBudget = 1024
	}
}

func compileGPTFallback(traits *ModelRuntimeTraits, bare, folded string) {
	traits.Flags |= TraitSupportsResponses
	traits.PromptCacheMinTokens = 1024
	if strings.Contains(bare, "gpt-5.6") || strings.Contains(folded, "gpt-5-6") {
		traits.Flags |= TraitExplicitPromptCache
	}
	if strings.Contains(bare, "tts") {
		traits.Flags |= TraitSupportsAudioSpeech
	}
	major, minor, ok := parseGPTVersion(bare)
	if ok && major >= 5 {
		traits.Flags |= TraitUsesMaxCompletionTokens
		traits.ThinkingStyle = ThinkingStyleEffort
		traits.Sampling = SamplingWhenReasoningOff
		traits.StopSequences = StopSequencesEmulated
		traits.DefaultEffortRank = 3
		if major > 5 || (major == 5 && minor >= 6) {
			traits.Flags |= TraitChatToolsRequireNoReasoning
		}
		rejectsNone := (major == 6 && minor == 1) || strings.HasPrefix(bare, "gpt-6-astra")
		switch {
		case major == 5 && minor == 0:
			traits.ThinkingMode = ThinkingAlwaysOn
			traits.AcceptedEfforts = EffortBitsetOf("minimal", "low", "medium", "high")
		case major == 5 && minor == 1:
			traits.ThinkingMode = ThinkingDefaultOn
			traits.AcceptedEfforts = EffortBitsetOf("none", "low", "medium", "high")
		case rejectsNone:
			traits.ThinkingMode = ThinkingAlwaysOn
			traits.AcceptedEfforts = EffortBitsetOf("low", "medium", "high", "xhigh")
		default:
			traits.ThinkingMode = ThinkingDefaultOn
			traits.AcceptedEfforts = EffortBitsetOf("none", "low", "medium", "high", "xhigh")
		}
		return
	}
	if strings.HasPrefix(bare, "gpt-3.5") || strings.HasPrefix(bare, "gpt-4") || strings.HasPrefix(bare, "chatgpt-") {
		traits.ThinkingMode = ThinkingUnsupported
		traits.MaxStopSequences = 4
	}
}

func compileGeminiFallback(traits *ModelRuntimeTraits, bare string) {
	traits.PromptCacheMinTokens = 4096
	traits.MaxStopSequences = 5
	major, minor, hasGen := parseGeminiGeneration(bare)
	if hasGen && major >= 3 {
		traits.Sampling = SamplingNone
	}
	isImage := strings.Contains(bare, "-image-") || strings.HasSuffix(bare, "-image") || strings.Contains(bare, "nano-banana")
	if isImage || (hasGen && (major < 2 || (major == 2 && minor < 5))) {
		traits.ThinkingMode = ThinkingUnsupported
		return
	}
	if strings.Contains(bare, "gemini-2.5") {
		traits.ThinkingStyle = ThinkingStyleBudget
		traits.DefaultEffortRank = 3
		if strings.HasPrefix(bare, "gemini-2.5-pro") {
			traits.ThinkingMode = ThinkingAlwaysOn
			traits.MinThinkingBudget = 128
		} else {
			traits.ThinkingMode = ThinkingDefaultOn
		}
		return
	}
	isLatest := strings.HasPrefix(bare, "gemini-") && strings.HasSuffix(bare, "-latest")
	traits.ThinkingMode = ThinkingAlwaysOn
	traits.ThinkingStyle = ThinkingStyleLevel
	traits.DefaultEffortRank = 4
	noMinimal := isLatest || (hasGen && major >= 4)
	if !noMinimal {
		for _, fam := range [...]string{"gemini-3-pro", "gemini-3.1-pro", "gemini-3.7-flash", "gemini-3.8-flash"} {
			if rest, ok := strings.CutPrefix(bare, fam); ok && (rest == "" || rest[0] == '-') {
				noMinimal = true
				break
			}
		}
	}
	rest, isHydrogen := strings.CutPrefix(bare, "gemini-4-hydrogen")
	supportsXHigh := isHydrogen && (rest == "" || rest[0] == '-')
	mask := EffortBitLow | EffortBitMedium | EffortBitHigh | EffortBitMax
	if !noMinimal {
		mask |= EffortBitMinimal
	}
	if supportsXHigh {
		mask |= EffortBitXHigh
	}
	traits.AcceptedEfforts = mask
}

func compileGrokFallback(traits *ModelRuntimeTraits, bare string) {
	if strings.Contains(bare, "non-reasoning") ||
		strings.HasPrefix(bare, "grok-build") ||
		strings.HasPrefix(bare, "grok-2") ||
		(strings.HasPrefix(bare, "grok-3") && !strings.Contains(bare, "mini")) {
		traits.ThinkingMode = ThinkingUnsupported
		return
	}
	traits.ThinkingMode = ThinkingDefaultOn
	traits.ThinkingStyle = ThinkingStyleEffort
	traits.DefaultEffortRank = 4
	supportsXHigh := strings.Contains(bare, "multi-agent")
	if !supportsXHigh {
		if minor := parseAfterPrefixInt(bare, "grok-4."); minor >= 6 && minor != 20 {
			supportsXHigh = true
		}
	}
	mask := EffortBitNone | EffortBitMinimal | EffortBitLow | EffortBitMedium | EffortBitHigh
	if supportsXHigh {
		mask |= EffortBitXHigh
	}
	traits.AcceptedEfforts = mask
}

func parseGPTVersion(bare string) (major, minor int, ok bool) {
	rest, found := strings.CutPrefix(bare, "gpt-")
	if !found {
		return 0, 0, false
	}
	if major, rest, ok = scanLeadingInt(rest); !ok {
		return 0, 0, false
	}
	if after, dotted := strings.CutPrefix(rest, "."); dotted {
		if minor, rest, ok = scanLeadingInt(after); !ok {
			return 0, 0, false
		}
	}
	if rest != "" && rest[0] != '-' {
		return 0, 0, false
	}
	return major, minor, true
}

func parseGeminiGeneration(bare string) (major, minor int, ok bool) {
	rest, found := strings.CutPrefix(bare, "gemini-")
	if !found {
		return 0, 0, false
	}
	version, _, _ := strings.Cut(rest, "-")
	majorText, minorText, hasMinor := strings.Cut(version, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil || major < 0 {
		return 0, 0, false
	}
	if hasMinor {
		if minor, err = strconv.Atoi(minorText); err != nil || minor < 0 {
			return 0, 0, false
		}
	}
	return major, minor, true
}

func parseAfterPrefixInt(s, prefix string) int {
	_, rest, ok := strings.Cut(s, prefix)
	if !ok {
		return 0
	}
	n, _, _ := scanLeadingInt(rest)
	return n
}

func scanLeadingInt(s string) (int, string, bool) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, s, false
	}
	n, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0, s, false
	}
	return n, s[end:], true
}

// MetadataHasEndpoint reports whether meta lists any of targetEndpoints.
func MetadataHasEndpoint(meta *ModelMetadata, targetEndpoints ...string) bool {
	if meta == nil || len(meta.Endpoints) == 0 {
		return false
	}
	for _, ep := range meta.Endpoints {
		trimmed := strings.TrimSpace(ep)
		if slices.Contains(targetEndpoints, trimmed) {
			return true
		}
	}
	return false
}
