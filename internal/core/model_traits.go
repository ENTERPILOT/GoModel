package core

import (
	"context"
	"math/bits"
	"slices"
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
	TraitGPT5PlusChatToolsPreamble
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

// EffortLevelForRank returns the canonical effort token for rank (0..6), or "".
func EffortLevelForRank(rank int8) string {
	if rank < 0 || int(rank) >= len(canonicalEffortRanks) {
		return ""
	}
	return canonicalEffortRanks[rank]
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

	if t.AcceptedEfforts&0b1111110 == 0 && t.AcceptedEfforts.Has(EffortBitDefault) {
		return "default", true
	}

	canonFam := CanonicalFamily(t.Family)
	if normalized == "xhigh" &&
		(canonFam == "claude" || canonFam == "gemini" || t.ThinkingStyle == ThinkingStyleLevel || t.ThinkingStyle == ThinkingStyleAdaptive) &&
		t.AcceptedEfforts.Has(EffortBitHigh) {
		return "high", true
	}

	for r := rank + 1; r < len(canonicalEffortRanks); r++ {
		if t.AcceptedEfforts.Has(EffortBitset(1 << uint(r))) {
			return canonicalEffortRanks[r], true
		}
	}
	for r := rank - 1; r >= 1; r-- {
		if t.AcceptedEfforts.Has(EffortBitset(1 << uint(r))) {
			return canonicalEffortRanks[r], true
		}
	}
	return normalized, true
}

// ClampEffortWithinCeiling maps effort via ClampEffort and, when ceiling is set
// and the mapped level would exceed ceiling (because the model lacked the
// intermediate level and rounded up), probes downward to the highest accepted
// level at or below ceiling. Falls back to the model's minimum when no accepted
// level fits within ceiling.
func (t ModelRuntimeTraits) ClampEffortWithinCeiling(effort, ceiling string) (mapped string, keep bool) {
	mapped, keep = t.ClampEffort(effort)
	if !keep {
		return "", false
	}
	ceilingRank := EffortRankIndex(ceiling)
	if ceilingRank < 0 || EffortRankIndex(effort) < 0 {
		return mapped, true
	}
	mappedRank := EffortRankIndex(mapped)
	if mappedRank >= 0 && mappedRank <= ceilingRank {
		return mapped, true
	}
	for r := ceilingRank; r >= 0; r-- {
		cand, candKeep := t.ClampEffort(canonicalEffortRanks[r])
		if !candKeep {
			if t.ThinkingMode == ThinkingOnDemand {
				return "", false
			}
			continue
		}
		if cr := EffortRankIndex(cand); cr >= 0 && cr <= ceilingRank {
			return cand, true
		}
	}
	return mapped, true
}

type modelRuntimeContextKey struct{}

type modelRuntimeValue struct {
	providerType string
	modelID      string
	metadata     *ModelMetadata
	traits       ModelRuntimeTraits
	hasTrait     bool
}

// WithModelRuntime attaches resolved ModelMetadata and precomputed
// ModelRuntimeTraits to ctx for O(1) zero-lock reads in downstream adapters.
func WithModelRuntime(ctx context.Context, meta *ModelMetadata, traits ModelRuntimeTraits) context.Context {
	return WithModelRuntimeFor(ctx, "", "", meta, traits)
}

// WithModelRuntimeFor attaches resolved ModelMetadata and precomputed
// ModelRuntimeTraits scoped to providerType and modelID.
func WithModelRuntimeFor(ctx context.Context, providerType, modelID string, meta *ModelMetadata, traits ModelRuntimeTraits) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, modelRuntimeContextKey{}, modelRuntimeValue{
		providerType: providerType,
		modelID:      modelID,
		metadata:     meta,
		traits:       traits,
		hasTrait:     true,
	})
}

// WithModelMetadata attaches ModelMetadata to ctx and compiles its runtime traits.
func WithModelMetadata(ctx context.Context, providerType, modelID string, meta *ModelMetadata) context.Context {
	return WithModelRuntimeFor(ctx, providerType, modelID, meta, CompileModelRuntimeTraits(providerType, modelID, meta))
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
// attached for the target model (or unscoped), recompiling on demand when ctx
// carries no traits or names a different model.
func ResolveModelTraits(ctx context.Context, providerType, modelID string) ModelRuntimeTraits {
	if ctx != nil {
		if v, ok := ctx.Value(modelRuntimeContextKey{}).(modelRuntimeValue); ok && v.hasTrait {
			if v.modelID == "" || modelID == "" || BareModelID(v.modelID) == BareModelID(modelID) {
				return v.traits
			}
			return CompileModelRuntimeTraits(providerType, modelID, nil)
		}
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
	if len(meta.Endpoints) > 0 {
		traits.Flags &^= TraitSupportsResponses | TraitSupportsMessagesEndpoint | TraitSupportsOpenAIMantlePath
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
