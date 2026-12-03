package geminiapi

import (
	"bytes"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

func applyGenerationConfig(chat *core.ChatRequest, cfg *GenerationConfig) error {
	if cfg == nil {
		return nil
	}
	chat.Temperature = cfg.Temperature
	chat.TopP = cfg.effectiveTopP()
	if maxTokens := cfg.effectiveMaxOutputTokens(); maxTokens != nil {
		if *maxTokens <= 0 {
			return core.NewInvalidRequestError("maxOutputTokens must be positive", nil).
				WithParam("generationConfig.maxOutputTokens")
		}
		val := *maxTokens
		chat.MaxTokens = &val
	}
	chat.Reasoning = convertThinkingConfig(cfg.effectiveThinkingConfig())

	extra := make(map[string]json.RawMessage)
	if stops := cfg.effectiveStopSequences(); len(stops) > 0 {
		if raw, err := json.Marshal(stops); err == nil {
			extra["stop"] = raw
		}
	}
	jsonSchema, geminiSchema := cfg.effectiveResponseJSONSchema(), cfg.effectiveResponseSchema()
	if jsonSchema != nil && geminiSchema != nil {
		return core.NewInvalidRequestError("generationConfig.responseSchema and responseJsonSchema are mutually exclusive", nil).
			WithParam("generationConfig.responseJsonSchema")
	}
	if strings.EqualFold(strings.TrimSpace(cfg.effectiveResponseMimeType()), "application/json") {
		rf, err := buildResponseFormat(firstRaw(jsonSchema, geminiSchema))
		if err != nil {
			return err
		}
		if raw, err := json.Marshal(rf); err == nil {
			extra["response_format"] = raw
		}
	}
	if len(extra) > 0 {
		chat.ExtraFields = core.UnknownJSONFieldsFromMap(extra)
	}
	return nil
}

func buildResponseFormat(rawSchema json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(rawSchema)
	if len(trimmed) == 0 || core.IsJSONNull(trimmed) {
		return map[string]any{"type": "json_object"}, nil
	}
	var parsed any
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil, core.NewInvalidRequestError("generationConfig.responseSchema: "+err.Error(), err).
			WithParam("generationConfig.responseSchema")
	}
	schemaMap, ok := parsed.(map[string]any)
	if !ok {
		return nil, core.NewInvalidRequestError("generationConfig.responseSchema must be a JSON object", nil).
			WithParam("generationConfig.responseSchema")
	}
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "response",
			"schema": normalizeSchemaObject(schemaMap),
		},
	}, nil
}

// convertThinkingConfig maps thinkingConfig onto the canonical reasoning
// effort. A level maps by name; a budget maps by the thresholds the Gemini
// provider uses the other way round (1024 low, 8192 medium, above that high).
// An explicit budget of 0 turns thinking off, which is not the same as an
// omitted setting: a dynamic budget (-1) and an empty config leave the model's
// default.
func convertThinkingConfig(tc *ThinkingConfig) *core.Reasoning {
	if tc == nil {
		return nil
	}
	switch level := strings.ToLower(strings.TrimSpace(tc.effectiveThinkingLevel())); level {
	case "none", "off", "disabled":
		return &core.Reasoning{Effort: "none"}
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return &core.Reasoning{Effort: level}
	}
	budget := tc.effectiveThinkingBudget()
	if budget == nil || *budget < 0 {
		return nil
	}
	switch {
	case *budget == 0:
		return &core.Reasoning{Effort: "none"}
	case *budget <= 1024:
		return &core.Reasoning{Effort: "low"}
	case *budget <= 8192:
		return &core.Reasoning{Effort: "medium"}
	}
	return &core.Reasoning{Effort: "high"}
}
