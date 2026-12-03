// Package geminiapi translates the Google Gemini generateContent API dialect
// to and from GoModel's canonical chat types. It is an ingress concern: it
// accepts Gemini wire requests from clients and renders responses and SSE
// streams back in that format, independent of which provider serves the turn.
package geminiapi

import (
	"bytes"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// GenerateContentRequest is the incoming Gemini generateContent /
// streamGenerateContent / countTokens request payload. Both camelCase and
// snake_case variants emitted by different Gemini SDKs are accepted.
type GenerateContentRequest struct {
	SystemInstruction      *Content          `json:"systemInstruction,omitempty"`
	SystemInstructionSnake *Content          `json:"system_instruction,omitempty"`
	Contents               []Content         `json:"contents"`
	Tools                  []Tool            `json:"tools,omitempty"`
	ToolConfig             *ToolConfig       `json:"toolConfig,omitempty"`
	ToolConfigSnake        *ToolConfig       `json:"tool_config,omitempty"`
	GenerationConfig       *GenerationConfig `json:"generationConfig,omitempty"`
	GenerationConfigSnake  *GenerationConfig `json:"generation_config,omitempty"`
	SafetySettings         []map[string]any  `json:"safetySettings,omitempty"`
	SafetySettingsSnake    []map[string]any  `json:"safety_settings,omitempty"`
	CachedContent          string            `json:"cachedContent,omitempty"`
	CachedContentSnake     string            `json:"cached_content,omitempty"`
}

// EffectiveSystemInstruction returns the camelCase systemInstruction when
// present, or falls back to the snake_case system_instruction variant.
func (r *GenerateContentRequest) EffectiveSystemInstruction() *Content {
	if r == nil {
		return nil
	}
	if r.SystemInstruction != nil {
		return r.SystemInstruction
	}
	return r.SystemInstructionSnake
}

// EffectiveToolConfig returns the camelCase toolConfig when present, or falls
// back to the snake_case tool_config variant.
func (r *GenerateContentRequest) EffectiveToolConfig() *ToolConfig {
	if r == nil {
		return nil
	}
	if r.ToolConfig != nil {
		return r.ToolConfig
	}
	return r.ToolConfigSnake
}

// EffectiveGenerationConfig returns the camelCase generationConfig when
// present, or falls back to the snake_case generation_config variant.
func (r *GenerateContentRequest) EffectiveGenerationConfig() *GenerationConfig {
	if r == nil {
		return nil
	}
	if r.GenerationConfig != nil {
		return r.GenerationConfig
	}
	return r.GenerationConfigSnake
}

// effectiveCachedContent returns cachedContent or its snake_case fallback.
func (r *GenerateContentRequest) effectiveCachedContent() string {
	if r.CachedContent != "" {
		return r.CachedContent
	}
	return r.CachedContentSnake
}

// Content represents a single conversation turn in Gemini requests and responses.
type Content struct {
	Role  string `json:"role,omitempty"`
	Parts []Part `json:"parts"`
}

// Part represents a single content element inside a Gemini Content turn.
type Part struct {
	Text                  string            `json:"text,omitempty"`
	Thought               bool              `json:"thought,omitempty"`
	ThoughtSignature      string            `json:"thoughtSignature,omitempty"`
	ThoughtSignatureSnake string            `json:"thought_signature,omitempty"`
	InlineData            *Blob             `json:"inlineData,omitempty"`
	InlineDataSnake       *Blob             `json:"inline_data,omitempty"`
	FileData              *FileData         `json:"fileData,omitempty"`
	FileDataSnake         *FileData         `json:"file_data,omitempty"`
	FunctionCall          *FunctionCall     `json:"functionCall,omitempty"`
	FunctionCallSnake     *FunctionCall     `json:"function_call,omitempty"`
	FunctionResponse      *FunctionResponse `json:"functionResponse,omitempty"`
	FunctionResponseSnake *FunctionResponse `json:"function_response,omitempty"`
}

// GetInlineData returns the inline binary blob from either camelCase or
// snake_case wire spellings.
func (p Part) GetInlineData() *Blob {
	if p.InlineData != nil {
		return p.InlineData
	}
	return p.InlineDataSnake
}

// GetFileData returns the file reference from either camelCase or snake_case
// wire spellings.
func (p Part) GetFileData() *FileData {
	if p.FileData != nil {
		return p.FileData
	}
	return p.FileDataSnake
}

// GetFunctionCall returns the function call from either camelCase or
// snake_case wire spellings.
func (p Part) GetFunctionCall() *FunctionCall {
	if p.FunctionCall != nil {
		return p.FunctionCall
	}
	return p.FunctionCallSnake
}

// GetFunctionResponse returns the function response from either camelCase or
// snake_case wire spellings.
func (p Part) GetFunctionResponse() *FunctionResponse {
	if p.FunctionResponse != nil {
		return p.FunctionResponse
	}
	return p.FunctionResponseSnake
}

// EffectiveThoughtSignature returns the thought signature from either
// camelCase or snake_case wire spellings.
func (p Part) EffectiveThoughtSignature() string {
	if p.ThoughtSignature != "" {
		return p.ThoughtSignature
	}
	return p.ThoughtSignatureSnake
}

// Blob holds inline base64-encoded media such as images or audio.
type Blob struct {
	MimeType      string `json:"mimeType,omitempty"`
	MimeTypeSnake string `json:"mime_type,omitempty"`
	Data          string `json:"data,omitempty"`
}

// EffectiveMimeType returns the MIME type from either mimeType or mime_type.
func (b *Blob) EffectiveMimeType() string {
	if b == nil {
		return ""
	}
	if b.MimeType != "" {
		return b.MimeType
	}
	return b.MimeTypeSnake
}

// FileData references an external or uploaded media URI.
type FileData struct {
	MimeType      string `json:"mimeType,omitempty"`
	MimeTypeSnake string `json:"mime_type,omitempty"`
	FileURI       string `json:"fileUri,omitempty"`
	FileURISnake  string `json:"file_uri,omitempty"`
}

// EffectiveMimeType returns the MIME type from either mimeType or mime_type.
func (f *FileData) EffectiveMimeType() string {
	if f == nil {
		return ""
	}
	if f.MimeType != "" {
		return f.MimeType
	}
	return f.MimeTypeSnake
}

// EffectiveFileURI returns the URI from either fileUri or file_uri.
func (f *FileData) EffectiveFileURI() string {
	if f == nil {
		return ""
	}
	if f.FileURI != "" {
		return f.FileURI
	}
	return f.FileURISnake
}

// FunctionCall represents a model-initiated tool invocation.
type FunctionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

// MarshalJSON preserves explicit empty argument objects ("args":{}) when Args
// is a non-nil empty map while omitting "args" when nil.
func (f FunctionCall) MarshalJSON() ([]byte, error) {
	if f.Args != nil && len(f.Args) == 0 {
		type alias struct {
			ID   string          `json:"id,omitempty"`
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		}
		return json.Marshal(alias{
			ID:   f.ID,
			Name: f.Name,
			Args: json.RawMessage("{}"),
		})
	}
	type alias FunctionCall
	return json.Marshal(alias(f))
}

// FunctionResponse represents a client-supplied tool execution result.
type FunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response,omitempty" swaggertype:"object"`
}

// GenerationConfig captures Gemini sampling, output format, and thinking knobs.
type GenerationConfig struct {
	Temperature             *float64        `json:"temperature,omitempty"`
	TopP                    *float64        `json:"topP,omitempty"`
	TopPSnake               *float64        `json:"top_p,omitempty"`
	TopK                    *int            `json:"topK,omitempty"`
	TopKSnake               *int            `json:"top_k,omitempty"`
	MaxOutputTokens         *int            `json:"maxOutputTokens,omitempty"`
	MaxOutputTokensSnake    *int            `json:"max_output_tokens,omitempty"`
	StopSequences           []string        `json:"stopSequences,omitempty"`
	StopSequencesSnake      []string        `json:"stop_sequences,omitempty"`
	ResponseMimeType        string          `json:"responseMimeType,omitempty"`
	ResponseMimeTypeSnake   string          `json:"response_mime_type,omitempty"`
	ResponseSchema          json.RawMessage `json:"responseSchema,omitempty" swaggertype:"object"`
	ResponseSchemaSnake     json.RawMessage `json:"response_schema,omitempty" swaggertype:"object"`
	ResponseJSONSchema      json.RawMessage `json:"responseJsonSchema,omitempty" swaggertype:"object"`
	ResponseJSONSchemaSnake json.RawMessage `json:"response_json_schema,omitempty" swaggertype:"object"`
	ThinkingConfig          *ThinkingConfig `json:"thinkingConfig,omitempty"`
	ThinkingConfigSnake     *ThinkingConfig `json:"thinking_config,omitempty"`
}

func (g *GenerationConfig) effectiveTopP() *float64 {
	if g.TopP != nil {
		return g.TopP
	}
	return g.TopPSnake
}

func (g *GenerationConfig) effectiveMaxOutputTokens() *int {
	if g.MaxOutputTokens != nil {
		return g.MaxOutputTokens
	}
	return g.MaxOutputTokensSnake
}

func (g *GenerationConfig) effectiveStopSequences() []string {
	if len(g.StopSequences) > 0 {
		return g.StopSequences
	}
	return g.StopSequencesSnake
}

func (g *GenerationConfig) effectiveResponseMimeType() string {
	if g.ResponseMimeType != "" {
		return g.ResponseMimeType
	}
	return g.ResponseMimeTypeSnake
}

// effectiveResponseSchema returns the Gemini (OpenAPI-style) response schema.
func (g *GenerationConfig) effectiveResponseSchema() json.RawMessage {
	return firstRaw(g.ResponseSchema, g.ResponseSchemaSnake)
}

// effectiveResponseJSONSchema returns the JSON Schema form of the response schema.
func (g *GenerationConfig) effectiveResponseJSONSchema() json.RawMessage {
	return firstRaw(g.ResponseJSONSchema, g.ResponseJSONSchemaSnake)
}

func (g *GenerationConfig) effectiveThinkingConfig() *ThinkingConfig {
	if g.ThinkingConfig != nil {
		return g.ThinkingConfig
	}
	return g.ThinkingConfigSnake
}

// ThinkingConfig controls Gemini reasoning budget or effort level.
type ThinkingConfig struct {
	IncludeThoughts      *bool  `json:"includeThoughts,omitempty"`
	IncludeThoughtsSnake *bool  `json:"include_thoughts,omitempty"`
	ThinkingBudget       *int   `json:"thinkingBudget,omitempty"`
	ThinkingBudgetSnake  *int   `json:"thinking_budget,omitempty"`
	ThinkingLevel        string `json:"thinkingLevel,omitempty"`
	ThinkingLevelSnake   string `json:"thinking_level,omitempty"`
}

func (t *ThinkingConfig) effectiveThinkingBudget() *int {
	if t.ThinkingBudget != nil {
		return t.ThinkingBudget
	}
	return t.ThinkingBudgetSnake
}

func (t *ThinkingConfig) effectiveThinkingLevel() string {
	if t.ThinkingLevel != "" {
		return t.ThinkingLevel
	}
	return t.ThinkingLevelSnake
}

// Tool declares callable functions available to the model.
type Tool struct {
	FunctionDeclarations      []FunctionDeclaration `json:"functionDeclarations,omitempty"`
	FunctionDeclarationsSnake []FunctionDeclaration `json:"function_declarations,omitempty"`
}

// EffectiveFunctionDeclarations returns function declarations from either
// camelCase or snake_case wire spellings.
func (t Tool) EffectiveFunctionDeclarations() []FunctionDeclaration {
	if len(t.FunctionDeclarations) > 0 {
		return t.FunctionDeclarations
	}
	return t.FunctionDeclarationsSnake
}

// FunctionDeclaration describes a single callable function and its parameter schema.
type FunctionDeclaration struct {
	Name                      string          `json:"name"`
	Description               string          `json:"description,omitempty"`
	Parameters                json.RawMessage `json:"parameters,omitempty" swaggertype:"object"`
	ParametersJSONSchema      json.RawMessage `json:"parametersJsonSchema,omitempty" swaggertype:"object"`
	ParametersJSONSchemaSnake json.RawMessage `json:"parameters_json_schema,omitempty" swaggertype:"object"`
}

// effectiveParametersJSONSchema returns the JSON Schema form of the parameters.
func (d FunctionDeclaration) effectiveParametersJSONSchema() json.RawMessage {
	return firstRaw(d.ParametersJSONSchema, d.ParametersJSONSchemaSnake)
}

// effectiveParameters returns the declaration's parameter schema in whichever
// form it was sent.
func (d FunctionDeclaration) effectiveParameters() json.RawMessage {
	return firstRaw(d.ParametersJSONSchema, d.ParametersJSONSchemaSnake, d.Parameters)
}

// firstRaw returns the first value that is present and not JSON null.
func firstRaw(values ...json.RawMessage) json.RawMessage {
	for _, raw := range values {
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !core.IsJSONNull(trimmed) {
			return trimmed
		}
	}
	return nil
}

// ToolConfig constrains how the model selects declared tools.
type ToolConfig struct {
	FunctionCallingConfig      *FunctionCallingConfig `json:"functionCallingConfig,omitempty"`
	FunctionCallingConfigSnake *FunctionCallingConfig `json:"function_calling_config,omitempty"`
}

func (tc *ToolConfig) effectiveFunctionCallingConfig() *FunctionCallingConfig {
	if tc == nil {
		return nil
	}
	if tc.FunctionCallingConfig != nil {
		return tc.FunctionCallingConfig
	}
	return tc.FunctionCallingConfigSnake
}

// FunctionCallingConfig configures tool calling mode and allowed functions.
type FunctionCallingConfig struct {
	Mode                      string   `json:"mode,omitempty"`
	AllowedFunctionNames      []string `json:"allowedFunctionNames,omitempty"`
	AllowedFunctionNamesSnake []string `json:"allowed_function_names,omitempty"`
}

// effectiveAllowedFunctionNames returns the non-blank allowed function names.
func (fc *FunctionCallingConfig) effectiveAllowedFunctionNames() []string {
	names := fc.AllowedFunctionNames
	if len(names) == 0 {
		names = fc.AllowedFunctionNamesSnake
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// GenerateContentResponse is the Gemini generateContent / streamGenerateContent
// response envelope.
type GenerateContentResponse struct {
	Candidates    []Candidate    `json:"candidates,omitempty"`
	UsageMetadata *UsageMetadata `json:"usageMetadata,omitempty"`
	ModelVersion  string         `json:"modelVersion,omitempty"`
	ResponseID    string         `json:"responseId,omitempty"`
}

// Candidate represents one generated response choice.
type Candidate struct {
	Content      Content `json:"content"`
	FinishReason string  `json:"finishReason,omitempty"`
	Index        int     `json:"index"`
}

// UsageMetadata reports token accounting for Gemini requests and responses.
type UsageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount,omitempty"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount,omitempty"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
	TotalTokenCount         int `json:"totalTokenCount"`
}

// CountTokensResponse is the Gemini :countTokens response body.
type CountTokensResponse struct {
	TotalTokens int `json:"totalTokens"`
}

// ModelInfo describes a model returned by GET /v1beta/models and
// GET /v1beta/models/<model>.
type ModelInfo struct {
	Name                       string   `json:"name"`
	DisplayName                string   `json:"displayName,omitempty"`
	Description                string   `json:"description,omitempty"`
	InputTokenLimit            int      `json:"inputTokenLimit,omitempty"`
	OutputTokenLimit           int      `json:"outputTokenLimit,omitempty"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods,omitempty"`
}

// ListModelsResponse is the Gemini GET /v1beta/models response envelope.
type ListModelsResponse struct {
	Models []ModelInfo `json:"models"`
}

// ErrorResponse is the Google API JSON error envelope.
type ErrorResponse struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail carries HTTP status, message, and GRPC status code in Gemini
// error responses.
type ErrorDetail struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}
