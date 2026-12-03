package geminiapi

import (
	"fmt"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

func convertTools(tools []Tool) ([]map[string]any, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	out := make([]map[string]any, 0, len(tools))
	for tIdx, tool := range tools {
		for dIdx, decl := range tool.EffectiveFunctionDeclarations() {
			name := strings.TrimSpace(decl.Name)
			if name == "" {
				return nil, core.NewInvalidRequestError(
					fmt.Sprintf("tools[%d].functionDeclarations[%d].name is required", tIdx, dIdx),
					nil,
				).WithParam("tools")
			}
			if decl.effectiveParametersJSONSchema() != nil && firstRaw(decl.Parameters) != nil {
				return nil, core.NewInvalidRequestError(
					fmt.Sprintf("tools[%d].functionDeclarations[%d]: parameters and parametersJsonSchema are mutually exclusive", tIdx, dIdx),
					nil,
				).WithParam("tools")
			}
			fn := map[string]any{"name": name}
			if decl.Description != "" {
				fn["description"] = decl.Description
			}
			if rawParams := decl.effectiveParameters(); rawParams != nil {
				var parsed any
				if err := json.Unmarshal(rawParams, &parsed); err != nil {
					return nil, core.NewInvalidRequestError(
						fmt.Sprintf("tools[%d].functionDeclarations[%d].parameters: %v", tIdx, dIdx, err),
						err,
					).WithParam("tools")
				}
				schemaMap, ok := parsed.(map[string]any)
				if !ok {
					return nil, core.NewInvalidRequestError(
						fmt.Sprintf("tools[%d].functionDeclarations[%d].parameters must be a JSON object", tIdx, dIdx),
						nil,
					).WithParam("tools")
				}
				fn["parameters"] = normalizeSchemaObject(schemaMap)
			}
			out = append(out, map[string]any{
				"type":     "function",
				"function": fn,
			})
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// convertToolChoice maps functionCallingConfig onto tool_choice. A subset of
// allowed functions becomes an allowed_tools choice, which every provider
// either supports or narrows the tool list for (core.NarrowToAllowedTools), so
// the model can never call a declared function outside the subset.
func convertToolChoice(tc *ToolConfig) any {
	fc := tc.effectiveFunctionCallingConfig()
	if fc == nil {
		return nil
	}
	allowed := fc.effectiveAllowedFunctionNames()
	switch strings.ToUpper(strings.TrimSpace(fc.Mode)) {
	case "AUTO", "VALIDATED":
		if len(allowed) > 0 {
			return allowedToolsChoice("auto", allowed)
		}
		return "auto"
	case "NONE":
		return "none"
	case "ANY":
		switch len(allowed) {
		case 0:
			return "required"
		case 1:
			return functionChoice(allowed[0])
		}
		return allowedToolsChoice("required", allowed)
	default:
		return nil
	}
}

func functionChoice(name string) map[string]any {
	return map[string]any{
		"type":     "function",
		"function": map[string]any{"name": name},
	}
}

func allowedToolsChoice(mode string, names []string) map[string]any {
	tools := make([]any, 0, len(names))
	for _, name := range names {
		tools = append(tools, functionChoice(name))
	}
	return map[string]any{
		"type":          "allowed_tools",
		"allowed_tools": map[string]any{"mode": mode, "tools": tools},
	}
}
