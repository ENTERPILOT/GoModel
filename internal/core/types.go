package core

import (
	"maps"

	"github.com/goccy/go-json"
)

// StreamOptions controls streaming behavior options.
// This is used to request usage data in streaming responses.
type StreamOptions struct {
	// IncludeUsage requests token usage information in streaming responses.
	// When true, the final streaming chunk will include usage statistics.
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// Reasoning configures reasoning behavior for models that support extended thinking.
// This is used with OpenAI's o-series models and other reasoning-capable models.
type Reasoning struct {
	// Effort controls how much reasoning effort the model should use.
	// Valid values are "low", "medium", "high", "xhigh", and "max".
	// "xhigh" and "max" are supported by newer models such as Claude Opus 4.8;
	// providers downgrade unsupported levels to their nearest equivalent.
	Effort string `json:"effort,omitempty"`
	// Summary requests a reasoning summary from the model (OpenAI Responses
	// API: "auto", "concise", "detailed"). The Responses API never emits
	// summaries unprompted, so empty asks for none there. A chat request the
	// gateway serves through the Responses API sends a summary only while
	// reasoning is on: the client's, or "auto" when it set none. With effort
	// "none", or without an effort on a model that does not reason, none is
	// sent.
	Summary string `json:"summary,omitempty"`
}

// ChatRequest represents the incoming chat completion request
type ChatRequest struct {
	Temperature       *float64          `json:"temperature,omitempty"`
	TopP              *float64          `json:"top_p,omitempty"`
	MaxTokens         *int              `json:"max_tokens,omitempty"`
	Model             string            `json:"model"`
	Provider          string            `json:"provider,omitempty"` // Gateway routing hint; stripped before upstream execution.
	Messages          []Message         `json:"messages"`
	Tools             []map[string]any  `json:"tools,omitempty"`
	ToolChoice        any               `json:"tool_choice,omitempty"` // string or object
	ParallelToolCalls *bool             `json:"parallel_tool_calls,omitempty"`
	Stream            bool              `json:"stream,omitempty"`
	StreamOptions     *StreamOptions    `json:"stream_options,omitempty"`
	Reasoning         *Reasoning        `json:"reasoning,omitempty"`
	User              string            `json:"user,omitempty"`
	ServiceTier       string            `json:"service_tier,omitempty"`
	ExtraFields       UnknownJSONFields `json:"-" swaggerignore:"true"`
	// PromptCachePlan carries gateway-internal, post-routing cache metadata.
	// It is never serialized to clients or upstream OpenAI-compatible APIs.
	PromptCachePlan *PromptCachePlan `json:"-" swaggerignore:"true"`
}

// GatewayCachePointField is the internal marker shared by provider cache
// planners and native request translators. It is never forwarded verbatim.
const GatewayCachePointField = "_gomodel_cache_point"

// PromptCachePlan identifies a provider-native cached prefix materialization.
type PromptCachePlan struct {
	Key string
}

func (r *ChatRequest) semanticSelector() (string, string) {
	if r == nil {
		return "", ""
	}
	return r.Model, r.Provider
}

// EnsureModel sets *model to the requested model when a provider response
// omits it, keeping responses OpenAI-compatible.
func EnsureModel(model *string, requested string) {
	if *model == "" {
		*model = requested
	}
}

// WithStreaming returns a shallow copy of the request with Stream set to true.
// This avoids mutating the caller's request object.
func (r *ChatRequest) WithStreaming() *ChatRequest {
	cp := *r
	cp.Stream = true
	return &cp
}

// MessageContent stores message content as either text or structured parts.
type MessageContent any

// Message represents a single message in the chat.
type Message struct {
	Role        string `json:"role"`
	ToolCallID  string `json:"tool_call_id,omitempty"`
	ContentNull bool   `json:"-"`
	// Content accepts either a plain string or an array of ContentPart values.
	// This preserves OpenAI-compatible multimodal chat payloads.
	Content MessageContent `json:"content"`
	//nolint:govet // Intentional duplicate json tag for Swagger docs: content is null OR string OR []ContentPart.
	// ContentSchema documents that `content` accepts either a plain string
	// or an array of ContentPart values.
	ContentSchema []ContentPart     `json:"content,omitempty" extensions:"x-oneOf=[{\"type\":\"null\"},{\"type\":\"string\"},{\"type\":\"array\",\"items\":{\"$ref\":\"#/definitions/core.ContentPart\"}}]"`
	ToolCalls     []ToolCall        `json:"tool_calls,omitempty"`
	ExtraFields   UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// ToolCall represents a single tool invocation emitted by a model.
type ToolCall struct {
	ID          string            `json:"id"`
	Type        string            `json:"type"`
	Function    FunctionCall      `json:"function"`
	ExtraFields UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// FunctionCall contains the function name and serialized arguments payload.
type FunctionCall struct {
	Name        string            `json:"name"`
	Arguments   string            `json:"arguments"`
	ExtraFields UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// ChatResponse represents the chat completion response
type ChatResponse struct {
	ID                string   `json:"id"`
	Object            string   `json:"object"`
	Model             string   `json:"model"`
	Provider          string   `json:"provider"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
	Choices           []Choice `json:"choices"`
	Usage             Usage    `json:"usage"`
	Created           int64    `json:"created"`
	// ExtraFields keeps provider response members the gateway does not model
	// (for example OpenRouter's top-level extras) so they reach the client.
	ExtraFields UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// Choice represents a single completion choice
type Choice struct {
	Message      ResponseMessage `json:"message"`
	FinishReason string          `json:"finish_reason"`
	Index        int             `json:"index"`
	Logprobs     json.RawMessage `json:"logprobs,omitempty" swaggertype:"object"`
	// StopSequence is the matched stop sequence when the provider reports one
	// natively (Anthropic stop_reason "stop_sequence"). OpenAI's finish_reason
	// "stop" conflates natural stops with stop-parameter hits, so this is an
	// extension field: present only when the provider knows the answer, in the
	// same spirit as the relayed reasoning_content extension.
	StopSequence string            `json:"stop_sequence,omitempty"`
	ExtraFields  UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// ResponseMessage represents a single assistant message in a chat response.
type ResponseMessage struct {
	Role    string         `json:"role"`
	Content MessageContent `json:"content"`
	//nolint:govet // Intentional duplicate json tag for Swagger docs: content is null OR string OR []ContentPart.
	ContentSchema []ContentPart     `json:"content,omitempty" extensions:"x-oneOf=[{\"type\":\"null\"},{\"type\":\"string\"},{\"type\":\"array\",\"items\":{\"$ref\":\"#/definitions/core.ContentPart\"}}]"`
	ToolCalls     []ToolCall        `json:"tool_calls,omitempty"`
	ExtraFields   UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// PromptTokensDetails holds extended input token breakdown (OpenAI/xAI).
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
	AudioTokens  int `json:"audio_tokens"`
	TextTokens   int `json:"text_tokens"`
	ImageTokens  int `json:"image_tokens"`
	// CacheWriteTokens is the part of the prompt written to the prompt cache
	// (OpenAI GPT-5.6+), billed at the cache-write rate. Omitted when zero
	// so providers that never report it do not gain the member.
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// CompletionTokensDetails holds extended output token breakdown (OpenAI/xAI).
type CompletionTokensDetails struct {
	ReasoningTokens          int `json:"reasoning_tokens"`
	AudioTokens              int `json:"audio_tokens"`
	AcceptedPredictionTokens int `json:"accepted_prediction_tokens"`
	RejectedPredictionTokens int `json:"rejected_prediction_tokens"`
}

// Usage represents token usage information
type Usage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	TotalTokens             int                      `json:"total_tokens"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	RawUsage                map[string]any           `json:"raw_usage,omitempty"`
}

// Model represents a single model in the models list
type Model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
	Created int64  `json:"created"`
	// MaxModelLen is the context limit a vLLM-style runtime reported for this
	// model. It is never serialized: only the vLLM discovery compatibility
	// response carries it, from a type GET /v1/models owns, so no other
	// response — /admin/models included — can surface it and the default
	// listing stays byte-for-byte what it was before the setting existed.
	MaxModelLen *int `json:"-"`
	// Metadata holds optional enrichment data (display name, pricing, capabilities, etc.).
	// May be nil if the model was not found in the external registry.
	Metadata *ModelMetadata `json:"metadata,omitempty"`
}

// ModelBehavior holds sparse request-adaptation and capability traits for a model.
type ModelBehavior struct {
	ThinkingMode                string   `json:"thinking_mode,omitempty" yaml:"thinking_mode,omitempty"`
	ThinkingStyle               string   `json:"thinking_style,omitempty" yaml:"thinking_style,omitempty"`
	ReasoningEfforts            []string `json:"reasoning_efforts,omitempty" yaml:"reasoning_efforts,omitempty"`
	DefaultReasoningEffort      string   `json:"default_reasoning_effort,omitempty" yaml:"default_reasoning_effort,omitempty"`
	MinThinkingBudget           *int     `json:"min_thinking_budget,omitempty" yaml:"min_thinking_budget,omitempty"`
	Sampling                    string   `json:"sampling,omitempty" yaml:"sampling,omitempty"`
	StopSequences               string   `json:"stop_sequences,omitempty" yaml:"stop_sequences,omitempty"`
	MaxStopSequences            *int     `json:"max_stop_sequences,omitempty" yaml:"max_stop_sequences,omitempty"`
	ForcedToolChoice            *bool    `json:"forced_tool_choice,omitempty" yaml:"forced_tool_choice,omitempty"`
	ChatToolsRequireNoReasoning *bool    `json:"chat_tools_require_no_reasoning,omitempty" yaml:"chat_tools_require_no_reasoning,omitempty"`
	UsesMaxCompletionTokens     *bool    `json:"uses_max_completion_tokens,omitempty" yaml:"uses_max_completion_tokens,omitempty"`
	MidTurnSystemMessages       *bool    `json:"mid_turn_system_messages,omitempty" yaml:"mid_turn_system_messages,omitempty"`
	ReasoningFormatParsed       *bool    `json:"reasoning_format_parsed,omitempty" yaml:"reasoning_format_parsed,omitempty"`
	PromptCacheMinTokens        *int     `json:"prompt_cache_min_tokens,omitempty" yaml:"prompt_cache_min_tokens,omitempty"`
	ExplicitPromptCache         *bool    `json:"explicit_prompt_cache,omitempty" yaml:"explicit_prompt_cache,omitempty"`
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

// IsEmpty reports whether b is nil or sets no behavior fields.
func (b *ModelBehavior) IsEmpty() bool {
	return b == nil ||
		(b.ThinkingMode == "" &&
			b.ThinkingStyle == "" &&
			len(b.ReasoningEfforts) == 0 &&
			b.DefaultReasoningEffort == "" &&
			b.MinThinkingBudget == nil &&
			b.Sampling == "" &&
			b.StopSequences == "" &&
			b.MaxStopSequences == nil &&
			b.ForcedToolChoice == nil &&
			b.ChatToolsRequireNoReasoning == nil &&
			b.UsesMaxCompletionTokens == nil &&
			b.MidTurnSystemMessages == nil &&
			b.ReasoningFormatParsed == nil &&
			b.PromptCacheMinTokens == nil &&
			b.ExplicitPromptCache == nil)
}

// Clone returns a deep copy of b.
func (b *ModelBehavior) Clone() *ModelBehavior {
	if b.IsEmpty() {
		return nil
	}
	out := *b
	if len(b.ReasoningEfforts) > 0 {
		out.ReasoningEfforts = append([]string(nil), b.ReasoningEfforts...)
	} else {
		out.ReasoningEfforts = nil
	}
	out.MinThinkingBudget = cloneIntPtr(b.MinThinkingBudget)
	out.MaxStopSequences = cloneIntPtr(b.MaxStopSequences)
	out.ForcedToolChoice = cloneBoolPtr(b.ForcedToolChoice)
	out.ChatToolsRequireNoReasoning = cloneBoolPtr(b.ChatToolsRequireNoReasoning)
	out.UsesMaxCompletionTokens = cloneBoolPtr(b.UsesMaxCompletionTokens)
	out.MidTurnSystemMessages = cloneBoolPtr(b.MidTurnSystemMessages)
	out.ReasoningFormatParsed = cloneBoolPtr(b.ReasoningFormatParsed)
	out.PromptCacheMinTokens = cloneIntPtr(b.PromptCacheMinTokens)
	out.ExplicitPromptCache = cloneBoolPtr(b.ExplicitPromptCache)
	return &out
}

// MergeBehavior merges override onto base field-by-field without mutating inputs.
func MergeBehavior(base, override *ModelBehavior) *ModelBehavior {
	if override == nil {
		return base.Clone()
	}
	if base == nil {
		return override.Clone()
	}
	out := base.Clone()
	if out == nil {
		return override.Clone()
	}
	if override.ThinkingMode != "" {
		out.ThinkingMode = override.ThinkingMode
	}
	if override.ThinkingStyle != "" {
		out.ThinkingStyle = override.ThinkingStyle
	}
	if len(override.ReasoningEfforts) > 0 {
		out.ReasoningEfforts = append([]string(nil), override.ReasoningEfforts...)
	}
	if override.DefaultReasoningEffort != "" {
		out.DefaultReasoningEffort = override.DefaultReasoningEffort
	}
	if override.MinThinkingBudget != nil {
		out.MinThinkingBudget = cloneIntPtr(override.MinThinkingBudget)
	}
	if override.Sampling != "" {
		out.Sampling = override.Sampling
	}
	if override.StopSequences != "" {
		out.StopSequences = override.StopSequences
	}
	if override.MaxStopSequences != nil {
		out.MaxStopSequences = cloneIntPtr(override.MaxStopSequences)
	}
	if override.ForcedToolChoice != nil {
		out.ForcedToolChoice = cloneBoolPtr(override.ForcedToolChoice)
	}
	if override.ChatToolsRequireNoReasoning != nil {
		out.ChatToolsRequireNoReasoning = cloneBoolPtr(override.ChatToolsRequireNoReasoning)
	}
	if override.UsesMaxCompletionTokens != nil {
		out.UsesMaxCompletionTokens = cloneBoolPtr(override.UsesMaxCompletionTokens)
	}
	if override.MidTurnSystemMessages != nil {
		out.MidTurnSystemMessages = cloneBoolPtr(override.MidTurnSystemMessages)
	}
	if override.ReasoningFormatParsed != nil {
		out.ReasoningFormatParsed = cloneBoolPtr(override.ReasoningFormatParsed)
	}
	if override.PromptCacheMinTokens != nil {
		out.PromptCacheMinTokens = cloneIntPtr(override.PromptCacheMinTokens)
	}
	if override.ExplicitPromptCache != nil {
		out.ExplicitPromptCache = cloneBoolPtr(override.ExplicitPromptCache)
	}
	return out
}

// ModelMetadata holds enriched metadata from the external model registry.
// YAML tags mirror the JSON field names so operators can declare metadata
// overrides in config.yaml in the same shape that appears in /v1/models output.
type ModelMetadata struct {
	DisplayName     string                  `json:"display_name,omitempty" yaml:"display_name,omitempty"`
	Description     string                  `json:"description,omitempty" yaml:"description,omitempty"`
	OwnedBy         string                  `json:"owned_by,omitempty" yaml:"owned_by,omitempty"`
	Family          string                  `json:"family,omitempty" yaml:"family,omitempty"`
	Modes           []string                `json:"modes,omitempty" yaml:"modes,omitempty"`
	Endpoints       []string                `json:"endpoints,omitempty" yaml:"endpoints,omitempty"`
	Categories      []ModelCategory         `json:"categories,omitempty" yaml:"categories,omitempty"`
	Tags            []string                `json:"tags,omitempty" yaml:"tags,omitempty"`
	ContextWindow   *int                    `json:"context_window,omitempty" yaml:"context_window,omitempty"`
	MaxOutputTokens *int                    `json:"max_output_tokens,omitempty" yaml:"max_output_tokens,omitempty"`
	Capabilities    map[string]bool         `json:"capabilities,omitempty" yaml:"capabilities,omitempty"`
	Behavior        *ModelBehavior          `json:"behavior,omitempty" yaml:"behavior,omitempty"`
	Rankings        map[string]ModelRanking `json:"rankings,omitempty" yaml:"rankings,omitempty"`
	Pricing         *ModelPricing           `json:"pricing,omitempty" yaml:"pricing,omitempty"`
	PricingSources  map[string]string       `json:"pricing_sources,omitempty" yaml:"-"`
}

// ModelRanking holds one benchmark or leaderboard entry for a model.
type ModelRanking struct {
	Score *float64 `json:"score,omitempty" yaml:"score,omitempty"`
	Elo   *float64 `json:"elo,omitempty" yaml:"elo,omitempty"`
	Rank  *int     `json:"rank,omitempty" yaml:"rank,omitempty"`
	AsOf  string   `json:"as_of,omitempty" yaml:"as_of,omitempty"`
}

// ModelCategory represents a model's functional category for UI grouping.
type ModelCategory string

const (
	CategoryAll            ModelCategory = "all"
	CategoryTextGeneration ModelCategory = "text_generation"
	CategoryEmbedding      ModelCategory = "embedding"
	CategoryImage          ModelCategory = "image"
	CategoryAudio          ModelCategory = "audio"
	CategoryVideo          ModelCategory = "video"
	CategoryUtility        ModelCategory = "utility"
)

// modeToCategory maps mode strings from the external registry to categories.
var modeToCategory = map[string]ModelCategory{
	"chat":                CategoryTextGeneration,
	"completion":          CategoryTextGeneration,
	"responses":           CategoryTextGeneration,
	"embedding":           CategoryEmbedding,
	"rerank":              CategoryEmbedding,
	"image_generation":    CategoryImage,
	"image_edit":          CategoryImage,
	"audio_transcription": CategoryAudio,
	"audio_speech":        CategoryAudio,
	"realtime":            CategoryAudio,
	"video_generation":    CategoryVideo,
	"video_edit":          CategoryVideo,
	"moderation":          CategoryUtility,
	"ocr":                 CategoryUtility,
	"search":              CategoryUtility,
	"code_interpreter":    CategoryUtility,
}

// CategoriesForModes returns deduplicated ModelCategory values for the given mode strings.
// Unrecognized modes are silently skipped.
func CategoriesForModes(modes []string) []ModelCategory {
	seen := make(map[ModelCategory]struct{}, len(modes))
	result := make([]ModelCategory, 0, len(modes))
	for _, mode := range modes {
		cat, ok := modeToCategory[mode]
		if !ok {
			continue
		}
		if _, dup := seen[cat]; dup {
			continue
		}
		seen[cat] = struct{}{}
		result = append(result, cat)
	}
	return result
}

// AllCategories returns the ordered list of categories for UI rendering.
func AllCategories() []ModelCategory {
	return []ModelCategory{
		CategoryAll,
		CategoryTextGeneration,
		CategoryEmbedding,
		CategoryImage,
		CategoryAudio,
		CategoryVideo,
		CategoryUtility,
	}
}

// ModelPricing holds pricing information for cost calculation.
type ModelPricing struct {
	Currency                string   `json:"currency" yaml:"currency"`
	InputPerMtok            *float64 `json:"input_per_mtok,omitempty" yaml:"input_per_mtok,omitempty"`
	OutputPerMtok           *float64 `json:"output_per_mtok,omitempty" yaml:"output_per_mtok,omitempty"`
	CachedInputPerMtok      *float64 `json:"cached_input_per_mtok,omitempty" yaml:"cached_input_per_mtok,omitempty"`
	CacheWritePerMtok       *float64 `json:"cache_write_per_mtok,omitempty" yaml:"cache_write_per_mtok,omitempty"`
	CacheWrite1hPerMtok     *float64 `json:"cache_write_1h_per_mtok,omitempty" yaml:"cache_write_1h_per_mtok,omitempty"` // Anthropic 1-hour TTL cache writes; cache_write_per_mtok prices the default 5-minute ones
	ReasoningOutputPerMtok  *float64 `json:"reasoning_output_per_mtok,omitempty" yaml:"reasoning_output_per_mtok,omitempty"`
	BatchInputPerMtok       *float64 `json:"batch_input_per_mtok,omitempty" yaml:"batch_input_per_mtok,omitempty"`
	BatchOutputPerMtok      *float64 `json:"batch_output_per_mtok,omitempty" yaml:"batch_output_per_mtok,omitempty"`
	AudioInputPerMtok       *float64 `json:"audio_input_per_mtok,omitempty" yaml:"audio_input_per_mtok,omitempty"`
	AudioOutputPerMtok      *float64 `json:"audio_output_per_mtok,omitempty" yaml:"audio_output_per_mtok,omitempty"`
	InputImagePerMtok       *float64 `json:"input_image_per_mtok,omitempty" yaml:"input_image_per_mtok,omitempty"`
	CachedInputImagePerMtok *float64 `json:"cached_input_image_per_mtok,omitempty" yaml:"cached_input_image_per_mtok,omitempty"`
	// OutputImagePerMtok prices generated image tokens, which providers bill at a
	// different rate from text output (Gemini 3 Pro Image: $120/Mtok image
	// output versus $12/Mtok text). It is the output rate on the image endpoints.
	OutputImagePerMtok *float64 `json:"output_image_per_mtok,omitempty" yaml:"output_image_per_mtok,omitempty"`
	// PerImage prices a returned image as a flat unit, for models that report no
	// token usage at all (DALL·E, Imagen, grok-imagine). It is an alternative
	// expression of the same charge as OutputImagePerMtok, never an addition to
	// it: catalog entries carry both, so only one may be applied (see
	// usage.CalculateGranularCost).
	PerImage          *float64           `json:"per_image,omitempty" yaml:"per_image,omitempty"`
	InputPerImage     *float64           `json:"input_per_image,omitempty" yaml:"input_per_image,omitempty"`
	PerSecondInput    *float64           `json:"per_second_input,omitempty" yaml:"per_second_input,omitempty"`
	PerSecondOutput   *float64           `json:"per_second_output,omitempty" yaml:"per_second_output,omitempty"`
	PerCharacterInput *float64           `json:"per_character_input,omitempty" yaml:"per_character_input,omitempty"`
	PerRequest        *float64           `json:"per_request,omitempty" yaml:"per_request,omitempty"`
	PerPage           *float64           `json:"per_page,omitempty" yaml:"per_page,omitempty"`
	Tiers             []ModelPricingTier `json:"tiers,omitempty" yaml:"tiers,omitempty"`
	// TimeWindows carry rates that replace the base prices during recurring
	// UTC windows (see ModelPricingTimeWindow). Base prices are the standard
	// (peak) rates; use AtTime to resolve the rates in effect at a moment.
	TimeWindows []ModelPricingTimeWindow `json:"time_windows,omitempty" yaml:"time_windows,omitempty"`
}

const (
	// ModelPricingSourceModelRegistry identifies pricing data from the model registry.
	ModelPricingSourceModelRegistry = "model_registry"
	// ModelPricingSourceConfigYAML identifies pricing data from config.yaml.
	ModelPricingSourceConfigYAML = "config_yaml"
)

// FieldSources returns non-empty pricing field names mapped to source.
// Callers should pass a non-empty source string. Tiered pricing is reported as
// the coarse "tiers" key rather than per-tier entries.
func (p *ModelPricing) FieldSources(source string) map[string]string {
	if p == nil || source == "" {
		return nil
	}
	out := make(map[string]string)
	add := func(name string, value *float64) {
		if value != nil {
			out[name] = source
		}
	}
	add("input_per_mtok", p.InputPerMtok)
	add("output_per_mtok", p.OutputPerMtok)
	add("cached_input_per_mtok", p.CachedInputPerMtok)
	add("cache_write_per_mtok", p.CacheWritePerMtok)
	add("cache_write_1h_per_mtok", p.CacheWrite1hPerMtok)
	add("reasoning_output_per_mtok", p.ReasoningOutputPerMtok)
	add("batch_input_per_mtok", p.BatchInputPerMtok)
	add("batch_output_per_mtok", p.BatchOutputPerMtok)
	add("audio_input_per_mtok", p.AudioInputPerMtok)
	add("audio_output_per_mtok", p.AudioOutputPerMtok)
	add("input_image_per_mtok", p.InputImagePerMtok)
	add("cached_input_image_per_mtok", p.CachedInputImagePerMtok)
	add("output_image_per_mtok", p.OutputImagePerMtok)
	add("per_image", p.PerImage)
	add("input_per_image", p.InputPerImage)
	add("per_second_input", p.PerSecondInput)
	add("per_second_output", p.PerSecondOutput)
	add("per_character_input", p.PerCharacterInput)
	add("per_request", p.PerRequest)
	add("per_page", p.PerPage)
	if len(p.Tiers) > 0 {
		out["tiers"] = source
	}
	if len(p.TimeWindows) > 0 {
		out["time_windows"] = source
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ModelPricingTier represents a volume-based pricing tier.
type ModelPricingTier struct {
	UpToTokens         *float64 `json:"up_to_tokens,omitempty" yaml:"up_to_tokens,omitempty"`
	UpToMtok           *float64 `json:"up_to_mtok,omitempty" yaml:"up_to_mtok,omitempty"`
	InputPerMtok       *float64 `json:"input_per_mtok,omitempty" yaml:"input_per_mtok,omitempty"`
	CachedInputPerMtok *float64 `json:"cached_input_per_mtok,omitempty" yaml:"cached_input_per_mtok,omitempty"`
	OutputPerMtok      *float64 `json:"output_per_mtok,omitempty" yaml:"output_per_mtok,omitempty"`
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

// CloneModelRanking returns a deep copy so the caller can mutate pointer
// fields (Score, Elo, Rank) without affecting the original.
func CloneModelRanking(r ModelRanking) ModelRanking {
	return ModelRanking{
		Score: cloneFloatPtr(r.Score),
		Elo:   cloneFloatPtr(r.Elo),
		Rank:  cloneIntPtr(r.Rank),
		AsOf:  r.AsOf,
	}
}

// Clone returns a deep copy so callers can safely mutate the result without
// affecting the original. Pointer fields, Tiers, and TimeWindows are re-allocated.
func (p *ModelPricing) Clone() *ModelPricing {
	if p == nil {
		return nil
	}
	out := *p
	out.InputPerMtok = cloneFloatPtr(p.InputPerMtok)
	out.OutputPerMtok = cloneFloatPtr(p.OutputPerMtok)
	out.CachedInputPerMtok = cloneFloatPtr(p.CachedInputPerMtok)
	out.CacheWritePerMtok = cloneFloatPtr(p.CacheWritePerMtok)
	out.CacheWrite1hPerMtok = cloneFloatPtr(p.CacheWrite1hPerMtok)
	out.ReasoningOutputPerMtok = cloneFloatPtr(p.ReasoningOutputPerMtok)
	out.BatchInputPerMtok = cloneFloatPtr(p.BatchInputPerMtok)
	out.BatchOutputPerMtok = cloneFloatPtr(p.BatchOutputPerMtok)
	out.AudioInputPerMtok = cloneFloatPtr(p.AudioInputPerMtok)
	out.AudioOutputPerMtok = cloneFloatPtr(p.AudioOutputPerMtok)
	out.InputImagePerMtok = cloneFloatPtr(p.InputImagePerMtok)
	out.CachedInputImagePerMtok = cloneFloatPtr(p.CachedInputImagePerMtok)
	out.OutputImagePerMtok = cloneFloatPtr(p.OutputImagePerMtok)
	out.PerImage = cloneFloatPtr(p.PerImage)
	out.InputPerImage = cloneFloatPtr(p.InputPerImage)
	out.PerSecondInput = cloneFloatPtr(p.PerSecondInput)
	out.PerSecondOutput = cloneFloatPtr(p.PerSecondOutput)
	out.PerCharacterInput = cloneFloatPtr(p.PerCharacterInput)
	out.PerRequest = cloneFloatPtr(p.PerRequest)
	out.PerPage = cloneFloatPtr(p.PerPage)
	if len(p.Tiers) > 0 {
		tiers := make([]ModelPricingTier, len(p.Tiers))
		for i, t := range p.Tiers {
			tiers[i] = ModelPricingTier{
				UpToTokens:         cloneFloatPtr(t.UpToTokens),
				UpToMtok:           cloneFloatPtr(t.UpToMtok),
				InputPerMtok:       cloneFloatPtr(t.InputPerMtok),
				CachedInputPerMtok: cloneFloatPtr(t.CachedInputPerMtok),
				OutputPerMtok:      cloneFloatPtr(t.OutputPerMtok),
			}
		}
		out.Tiers = tiers
	} else {
		out.Tiers = nil
	}
	out.TimeWindows = cloneTimeWindows(p.TimeWindows)
	return &out
}

// Clone returns a deep copy so callers can safely mutate the result without
// affecting the original. Slices, maps, and pointer fields are re-allocated.
func (m *ModelMetadata) Clone() *ModelMetadata {
	if m == nil {
		return nil
	}
	out := *m
	if len(m.Modes) > 0 {
		out.Modes = append([]string(nil), m.Modes...)
	} else {
		out.Modes = nil
	}
	if len(m.Endpoints) > 0 {
		out.Endpoints = append([]string(nil), m.Endpoints...)
	} else {
		out.Endpoints = nil
	}
	if len(m.Categories) > 0 {
		out.Categories = append([]ModelCategory(nil), m.Categories...)
	} else {
		out.Categories = nil
	}
	if len(m.Tags) > 0 {
		out.Tags = append([]string(nil), m.Tags...)
	} else {
		out.Tags = nil
	}
	if len(m.Capabilities) > 0 {
		caps := make(map[string]bool, len(m.Capabilities))
		maps.Copy(caps, m.Capabilities)
		out.Capabilities = caps
	} else {
		out.Capabilities = nil
	}
	if len(m.Rankings) > 0 {
		ranks := make(map[string]ModelRanking, len(m.Rankings))
		for k, v := range m.Rankings {
			ranks[k] = CloneModelRanking(v)
		}
		out.Rankings = ranks
	} else {
		out.Rankings = nil
	}
	out.ContextWindow = cloneIntPtr(m.ContextWindow)
	out.MaxOutputTokens = cloneIntPtr(m.MaxOutputTokens)
	out.Behavior = m.Behavior.Clone()
	out.Pricing = m.Pricing.Clone()
	if len(m.PricingSources) > 0 {
		out.PricingSources = make(map[string]string, len(m.PricingSources))
		maps.Copy(out.PricingSources, m.PricingSources)
	} else {
		out.PricingSources = nil
	}
	return &out
}

// ModelsResponse represents the response from the /v1/models endpoint
type ModelsResponse struct {
	Object string  `json:"object"`
	Data   []Model `json:"data"`
}

// EmbeddingRequest represents the incoming embeddings request (OpenAI-compatible).
type EmbeddingRequest struct {
	Model          string            `json:"model"`
	Provider       string            `json:"provider,omitempty"` // Gateway routing hint; stripped before upstream execution.
	Input          any               `json:"input"`
	EncodingFormat string            `json:"encoding_format,omitempty"`
	Dimensions     *int              `json:"dimensions,omitempty"`
	ExtraFields    UnknownJSONFields `json:"-" swaggerignore:"true"`
}

func (r *EmbeddingRequest) semanticSelector() (string, string) {
	if r == nil {
		return "", ""
	}
	return r.Model, r.Provider
}

// EmbeddingResponse represents the embeddings response (OpenAI-compatible).
type EmbeddingResponse struct {
	Object   string          `json:"object"`
	Data     []EmbeddingData `json:"data"`
	Model    string          `json:"model"`
	Provider string          `json:"provider"`
	Usage    EmbeddingUsage  `json:"usage"`
}

// EmbeddingData represents a single embedding data point.
// Embedding is json.RawMessage to support both float arrays and base64-encoded strings.
type EmbeddingData struct {
	Object    string          `json:"object"`
	Embedding json.RawMessage `json:"embedding" swaggertype:"object"`
	Index     int             `json:"index"`
}

// EmbeddingUsage represents token usage information for embeddings.
//
// RawUsage carries provider-reported usage members that have no typed field,
// mirroring Usage.RawUsage on the chat surface. usage.ExtractFromEmbeddingResponse
// forwards it to the cost pipeline, which is what lets a provider that returns
// an exact per-request charge (Eden AI reports one as a root-level "cost")
// have that figure recorded instead of a rate-card reconstruction. Providers
// that report nothing extra leave it nil.
type EmbeddingUsage struct {
	PromptTokens int            `json:"prompt_tokens"`
	TotalTokens  int            `json:"total_tokens"`
	RawUsage     map[string]any `json:"raw_usage,omitempty"`
}
