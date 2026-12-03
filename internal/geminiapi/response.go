package geminiapi

import (
	"slices"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// FromChatResponse converts a canonical *core.ChatResponse into a Gemini
// *GenerateContentResponse.
func FromChatResponse(resp *core.ChatResponse) *GenerateContentResponse {
	if resp == nil {
		return &GenerateContentResponse{
			Candidates: []Candidate{},
		}
	}

	out := &GenerateContentResponse{
		Candidates:    make([]Candidate, 0, len(resp.Choices)),
		UsageMetadata: usageMetadataFromCore(resp.Usage),
		ModelVersion:  resp.Model,
		ResponseID:    resp.ID,
	}

	for i, choice := range resp.Choices {
		parts := make([]Part, 0, 2+len(choice.Message.ToolCalls))
		if reasoning := extractReasoningText(choice.Message.ExtraFields); reasoning != "" {
			parts = append(parts, Part{
				Text:    reasoning,
				Thought: true,
			})
		}
		if text := core.ExtractTextContent(choice.Message.Content); text != "" {
			parts = append(parts, Part{
				Text:             text,
				ThoughtSignature: thoughtSignatureFromFields(choice.Message.ExtraFields),
			})
		}
		for _, tc := range choice.Message.ToolCalls {
			parts = append(parts, Part{
				FunctionCall: &FunctionCall{
					ID:   tc.ID,
					Name: tc.Function.Name,
					Args: parseToolArgs(tc.Function.Arguments),
				},
				ThoughtSignature: thoughtSignatureFromFields(tc.ExtraFields),
			})
		}

		idx := choice.Index
		if idx == 0 && i > 0 {
			idx = i
		}
		out.Candidates = append(out.Candidates, Candidate{
			Content: Content{
				Role:  "model",
				Parts: parts,
			},
			FinishReason: mapFinishReason(choice.FinishReason),
			Index:        idx,
		})
	}
	return out
}

// ModelInfoFromCore converts a canonical core.Model into a Gemini ModelInfo.
func ModelInfoFromCore(model core.Model) ModelInfo {
	info := ModelInfo{
		Name:                       "models/" + model.ID,
		DisplayName:                model.ID,
		SupportedGenerationMethods: []string{},
	}
	if generatesContent(model.Metadata) {
		info.SupportedGenerationMethods = []string{
			core.GeminiActionGenerateContent,
			core.GeminiActionStreamGenerateContent,
			core.GeminiActionCountTokens,
		}
	}
	if model.Metadata != nil {
		if model.Metadata.DisplayName != "" {
			info.DisplayName = model.Metadata.DisplayName
		}
		info.Description = model.Metadata.Description
		if model.Metadata.ContextWindow != nil && *model.Metadata.ContextWindow > 0 {
			info.InputTokenLimit = *model.Metadata.ContextWindow
		}
		if model.Metadata.MaxOutputTokens != nil && *model.Metadata.MaxOutputTokens > 0 {
			info.OutputTokenLimit = *model.Metadata.MaxOutputTokens
		}
	}
	return info
}

// generatesContent reports whether a model serves chat, which is what
// generateContent is translated to: its modes name chat or responses. A model
// with no recorded mode is assumed to, unless it is catalogued as a utility
// model (moderation, OCR, search).
func generatesContent(metadata *core.ModelMetadata) bool {
	if metadata == nil {
		return true
	}
	if len(metadata.Modes) == 0 {
		return !slices.Contains(metadata.Categories, core.CategoryUtility)
	}
	return slices.ContainsFunc(metadata.Modes, func(mode string) bool {
		return mode == "chat" || mode == "responses"
	})
}

// FromModels formats GoModel's catalog as a Gemini ListModelsResponse.
func FromModels(models []core.Model) *ListModelsResponse {
	out := &ListModelsResponse{
		Models: make([]ModelInfo, 0, len(models)),
	}
	for _, model := range models {
		out.Models = append(out.Models, ModelInfoFromCore(model))
	}
	return out
}

func extractReasoningText(fields core.UnknownJSONFields) string {
	for _, key := range [...]string{"reasoning_content", "reasoning"} {
		raw := fields.Lookup(key)
		if len(raw) == 0 {
			continue
		}
		var text string
		if err := json.Unmarshal(raw, &text); err == nil && text != "" {
			return text
		}
	}
	return ""
}

func thoughtSignatureFromFields(fields core.UnknownJSONFields) string {
	if raw := fields.ExtraContent(core.ExtraContentVendorGoogle); len(raw) > 0 {
		var googleExtra struct {
			ThoughtSignature string `json:"thought_signature"`
		}
		if err := json.Unmarshal(raw, &googleExtra); err == nil && googleExtra.ThoughtSignature != "" {
			return googleExtra.ThoughtSignature
		}
	}
	for _, key := range [...]string{"_thought_signature", "thought_signature", "thoughtSignature"} {
		raw := fields.Lookup(key)
		if len(raw) == 0 {
			continue
		}
		var sig string
		if err := json.Unmarshal(raw, &sig); err == nil && sig != "" {
			return sig
		}
	}
	return ""
}

// parseToolArgs decodes a tool call's arguments string into the JSON object
// functionCall.args holds. Anything else (empty, null, an array, a scalar,
// invalid JSON) becomes {}: Gemini SDKs decode args as an object only, and
// wrapping the value in a made-up field would change the tool's input.
func parseToolArgs(rawArgs string) map[string]any {
	var args map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(rawArgs)), &args); err != nil || args == nil {
		return map[string]any{}
	}
	return args
}

func mapFinishReason(finishReason string) string {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	default:
		return "STOP"
	}
}

func usageMetadataFromCore(usage core.Usage) *UsageMetadata {
	thoughts := 0
	if usage.CompletionTokensDetails != nil && usage.CompletionTokensDetails.ReasoningTokens > 0 {
		thoughts = usage.CompletionTokensDetails.ReasoningTokens
	} else if t := intFromRaw(usage.RawUsage["thoughts_token_count"]); t > 0 {
		thoughts = t
	}

	cached := 0
	if usage.PromptTokensDetails != nil && usage.PromptTokensDetails.CachedTokens > 0 {
		cached = usage.PromptTokensDetails.CachedTokens
	} else if c := intFromRaw(usage.RawUsage["cached_content_token_count"]); c > 0 {
		cached = c
	} else if c := intFromRaw(usage.RawUsage["cache_read_input_tokens"]); c > 0 {
		cached = c
	}
	return newUsageMetadata(usage.PromptTokens, usage.CompletionTokens, thoughts, cached, usage.TotalTokens)
}

// newUsageMetadata renders chat token counts in the Gemini shape. Chat
// completion tokens include reasoning, while Gemini reports thoughts apart
// from candidatesTokenCount (total = prompt + candidates + thoughts), so the
// reasoning tokens are taken out of the candidates. The response and the
// stream converter both render through here so the two agree.
func newUsageMetadata(prompt, completion, thoughts, cached, total int) *UsageMetadata {
	thoughts = min(max(thoughts, 0), completion)
	if total == 0 {
		total = prompt + completion
	}
	return &UsageMetadata{
		PromptTokenCount:        prompt,
		CandidatesTokenCount:    completion - thoughts,
		ThoughtsTokenCount:      thoughts,
		CachedContentTokenCount: cached,
		TotalTokenCount:         total,
	}
}

func intFromRaw(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0
		}
		return int(n)
	default:
		return 0
	}
}
