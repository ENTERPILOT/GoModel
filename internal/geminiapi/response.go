package geminiapi

import (
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

var defaultSupportedGenerationMethods = []string{
	"generateContent",
	"streamGenerateContent",
	"countTokens",
}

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
				Text: text,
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
		SupportedGenerationMethods: append([]string(nil), defaultSupportedGenerationMethods...),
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

func parseToolArgs(rawArgs string) map[string]any {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return map[string]any{"_raw": trimmed}
	}
	switch v := decoded.(type) {
	case nil:
		return map[string]any{}
	case map[string]any:
		if v == nil {
			return map[string]any{}
		}
		return v
	default:
		return map[string]any{"value": v}
	}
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
	prompt := usage.PromptTokens
	candidates := usage.CompletionTokens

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

	total := usage.TotalTokens
	if total == 0 && (prompt > 0 || candidates > 0) {
		total = prompt + candidates
	}

	return &UsageMetadata{
		PromptTokenCount:        prompt,
		CandidatesTokenCount:    candidates,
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
