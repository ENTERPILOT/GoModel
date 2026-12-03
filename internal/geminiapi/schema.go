package geminiapi

import (
	"slices"
	"strings"
)

// normalizeSchemaObject lowers Gemini OpenAPI 3.0 schemas to standard
// lowercase JSON Schema accepted by OpenAI/DeepSeek/Anthropic providers.
func normalizeSchemaObject(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	out := make(map[string]any, len(schema))
	for key, val := range schema {
		switch key {
		case "nullable", "propertyOrdering":
			// Gemini/OpenAPI-only keywords JSON Schema does not have. nullable
			// is re-expressed below (acceptNull); propertyOrdering is dropped.
			continue
		case "type":
			switch t := val.(type) {
			case string:
				if lower, ok := normalizeSchemaTypeName(t); ok {
					out["type"] = lower
				}
			case []any:
				lowered := make([]any, 0, len(t))
				for _, elem := range t {
					if s, ok := elem.(string); ok {
						if lower, ok := normalizeSchemaTypeName(s); ok {
							lowered = append(lowered, lower)
						}
					} else {
						lowered = append(lowered, elem)
					}
				}
				if len(lowered) > 0 {
					out["type"] = lowered
				}
			default:
				out["type"] = val
			}
		case "required":
			if reqSlice, ok := val.([]any); ok && len(reqSlice) == 0 {
				continue
			}
			if val == nil {
				continue
			}
			out["required"] = val
		case "properties", "$defs", "definitions", "patternProperties":
			if childMap, ok := val.(map[string]any); ok {
				out[key] = normalizeSchemaMap(childMap)
			} else {
				out[key] = val
			}
		case "items", "additionalProperties", "not", "if", "then", "else":
			out[key] = normalizeSchemaNode(val)
		case "anyOf", "oneOf", "allOf", "prefixItems":
			if slice, ok := val.([]any); ok {
				normalized := make([]any, len(slice))
				for i, item := range slice {
					normalized[i] = normalizeSchemaNode(item)
				}
				out[key] = normalized
			} else {
				out[key] = val
			}
		default:
			out[key] = val
		}
	}

	if t, ok := out["type"].(string); ok && t == "object" {
		if props, exists := out["properties"]; !exists || props == nil {
			out["properties"] = map[string]any{}
		}
	}
	if nullable, _ := schema["nullable"].(bool); nullable {
		acceptNull(out)
	}
	return out
}

// acceptNull expresses OpenAPI's nullable: true in JSON Schema, which has no
// such keyword: null joins the type, or the anyOf alternatives of a schema
// without a type of its own, and an enum lists it among its values.
func acceptNull(schema map[string]any) {
	switch t := schema["type"].(type) {
	case string:
		if t != "null" {
			schema["type"] = []any{t, "null"}
		}
	case []any:
		if !slices.Contains(t, any("null")) {
			schema["type"] = append(t, "null")
		}
	default:
		if anyOf, ok := schema["anyOf"].([]any); ok {
			schema["anyOf"] = append(anyOf, map[string]any{"type": "null"})
		}
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, nil) {
		schema["enum"] = append(enum, nil)
	}
}

func normalizeSchemaTypeName(raw string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return lower, lower != "" && lower != "type_unspecified"
}

func normalizeSchemaMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for name, val := range m {
		// Property names are caller-defined parameter names (e.g. "type",
		// "nullable") and must not be treated as schema keywords.
		out[name] = normalizeSchemaNode(val)
	}
	return out
}

func normalizeSchemaNode(v any) any {
	switch node := v.(type) {
	case map[string]any:
		return normalizeSchemaObject(node)
	case []any:
		out := make([]any, len(node))
		for i, item := range node {
			out[i] = normalizeSchemaNode(item)
		}
		return out
	default:
		return v
	}
}
