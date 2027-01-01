package core

import (
	"strconv"
	"strings"
)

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
	if _, after, ok := strings.Cut(m, "openai."); ok &&
		(strings.HasPrefix(after, "gpt-") || strings.HasPrefix(after, "chatgpt-") ||
			(len(after) >= 2 && after[0] == 'o' && after[1] >= '0' && after[1] <= '9')) {
		return after
	}
	return m
}

// CanonicalFamily maps subtype family labels (such as "claude-sonnet" or
// "gpt-5.5") onto the canonical model-family slug ("claude", "gpt", ...).
func CanonicalFamily(family string) string {
	f := strings.ToLower(strings.TrimSpace(family))
	if f == "" {
		return ""
	}
	switch {
	case f == "claude" || strings.HasPrefix(f, "claude-"):
		return "claude"
	case f == "gpt-oss" || strings.HasPrefix(f, "gpt-oss-"):
		return "gpt-oss"
	case f == "gpt-image" || strings.HasPrefix(f, "gpt-image-"):
		return "gpt-image"
	case f == "o-series" || (len(f) >= 2 && f[0] == 'o' && f[1] >= '0' && f[1] <= '9'):
		return "o-series"
	case f == "gpt" || strings.HasPrefix(f, "gpt-") || strings.HasPrefix(f, "chatgpt-"):
		return "gpt"
	case f == "gemini" || strings.HasPrefix(f, "gemini-"):
		return "gemini"
	case f == "gemma" || strings.HasPrefix(f, "gemma-"):
		return "gemma"
	case f == "qwen" || strings.HasPrefix(f, "qwen") || strings.HasPrefix(f, "qwq"):
		return "qwen"
	case f == "deepseek" || strings.HasPrefix(f, "deepseek-"):
		return "deepseek"
	case f == "glm" || strings.HasPrefix(f, "glm-"):
		return "glm"
	case f == "grok" || strings.HasPrefix(f, "grok-"):
		return "grok"
	case f == "minimax" || strings.HasPrefix(f, "minimax-"):
		return "minimax"
	case f == "command" || strings.HasPrefix(f, "command-"):
		return "command"
	default:
		return f
	}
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

	idFamily, owner := inferFamilyFromBare(bare)
	ruleFamily := idFamily
	if ruleFamily == "" {
		ruleFamily = CanonicalFamily(explicitFamily)
	}
	displayFamily := idFamily
	if explicitFamily != "" {
		displayFamily = explicitFamily
	}
	if explicitOwner != "" {
		owner = explicitOwner
	}

	traits := ModelRuntimeTraits{
		Family:            displayFamily,
		OwnedBy:           owner,
		DefaultEffortRank: -1,
	}

	if strings.HasPrefix(rawLower, "openai.gpt-5.") ||
		strings.HasPrefix(rawLower, "google.gemma-4-") ||
		strings.HasPrefix(rawLower, "xai.grok-4.3") {
		traits.Flags |= TraitSupportsOpenAIMantlePath
	}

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

	switch ruleFamily {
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
		if bare == "glm-5.3" || strings.HasPrefix(bare, "glm-5.3-") || strings.HasPrefix(bare, "glm-5p3-") {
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

	if pt == "groq" && ruleFamily != "gpt-oss" && (ruleFamily != "qwen" || !strings.Contains(bare, "qwen3")) {
		traits.ThinkingMode = ThinkingUnsupported
	}

	if pt == "commandcode" && (strings.HasPrefix(bare, "claude-") || ruleFamily == "claude") {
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
		traits.Flags |= TraitUsesMaxCompletionTokens | TraitGPT5PlusChatToolsPreamble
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
		switch {
		case bare == "gemini-2.5-flash-lite" || strings.HasPrefix(bare, "gemini-2.5-flash-lite-"):
			traits.ThinkingMode = ThinkingOnDemand
		case strings.HasPrefix(bare, "gemini-2.5-pro"):
			traits.ThinkingMode = ThinkingAlwaysOn
			traits.DefaultEffortRank = 3
			traits.MinThinkingBudget = 128
		default:
			traits.ThinkingMode = ThinkingDefaultOn
			traits.DefaultEffortRank = 3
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
