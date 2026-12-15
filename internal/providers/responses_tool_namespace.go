package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"strconv"
	"strings"
)

const maxChatToolNameLength = 64

// ResponsesToolName identifies a function tool declared inside a Responses namespace.
type ResponsesToolName struct {
	Namespace string
	Name      string
}

// ResponsesToolNameMap maps flattened Chat tool names for one request.
type ResponsesToolNameMap struct {
	byFlat    map[string]ResponsesToolName
	flatTools map[string]struct{}
}

func (m *ResponsesToolNameMap) Decode(flat string) (ResponsesToolName, bool) {
	if m == nil {
		return ResponsesToolName{}, false
	}
	tool, ok := m.byFlat[flat]
	return tool, ok
}

func (m *ResponsesToolNameMap) Encode(namespace, name string) string {
	namespace, name = strings.TrimSpace(namespace), strings.TrimSpace(name)
	if namespace == "" {
		return name
	}
	if m != nil {
		for flat, source := range m.byFlat {
			if source.Namespace == namespace && source.Name == name {
				return flat
			}
		}
	}
	return flattenNamespaceToolName(namespace, name, nil)
}

func flattenNamespaceToolName(namespace, name string, used map[string]struct{}) string {
	base := sanitizeChatToolNamePart(namespace) + "__" + sanitizeChatToolNamePart(name)
	if len(base) <= maxChatToolNameLength {
		if _, taken := used[base]; !taken {
			return base
		}
	}
	hash := toolNameHash(namespace, name)
	for attempt := 0; ; attempt++ {
		suffix := "_" + hash
		if attempt > 0 {
			suffix += strconv.Itoa(attempt)
		}
		candidate := base
		if limit := maxChatToolNameLength - len(suffix); len(candidate) > limit {
			candidate = candidate[:limit]
		}
		if _, taken := used[candidate+suffix]; !taken {
			return candidate + suffix
		}
	}
}

// sanitizeChatToolNamePart keeps [A-Za-z0-9_-], replacing anything else.
func sanitizeChatToolNamePart(value string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, value)
}

func toolNameHash(namespace, name string) string {
	sum := sha256.Sum256([]byte(namespace + "\x00" + name))
	return hex.EncodeToString(sum[:8])
}

func firstToolNames(candidates []*ResponsesToolNameMap) *ResponsesToolNameMap {
	for _, candidate := range candidates {
		if candidate != nil {
			return candidate
		}
	}
	return nil
}

func responsesToolCallName(flat string, toolNames *ResponsesToolNameMap) (name, namespace string) {
	if decoded, ok := toolNames.Decode(flat); ok {
		return decoded.Name, decoded.Namespace
	}
	return flat, ""
}

// normalizeResponsesToolsForChat expands namespaces and omits hosted tools.
func normalizeResponsesToolsForChat(tools []map[string]any) ([]map[string]any, *ResponsesToolNameMap) {
	if len(tools) == 0 {
		return nil, nil
	}

	names := &ResponsesToolNameMap{
		byFlat:    make(map[string]ResponsesToolName),
		flatTools: make(map[string]struct{}),
	}
	used := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if toolType, _ := tool["type"].(string); strings.TrimSpace(toolType) != "function" {
			continue
		}
		function, _ := normalizeResponsesToolForChat(tool)["function"].(map[string]any)
		if name, _ := function["name"].(string); strings.TrimSpace(name) != "" {
			used[name] = struct{}{}
			names.flatTools[name] = struct{}{}
		}
	}

	normalized := make([]map[string]any, 0, len(tools))
	seen := make(map[ResponsesToolName]struct{})
	for _, tool := range tools {
		switch toolType, _ := tool["type"].(string); strings.TrimSpace(toolType) {
		case "function":
			normalized = append(normalized, normalizeResponsesToolForChat(tool))
		case "namespace":
			namespace, _ := tool["name"].(string)
			for _, rawMember := range namespaceFunctionTools(tool["tools"]) {
				function := namespaceMemberFunction(rawMember)
				name, _ := function["name"].(string)
				pair := ResponsesToolName{Namespace: strings.TrimSpace(namespace), Name: strings.TrimSpace(name)}
				if function == nil || pair.Namespace == "" || pair.Name == "" {
					continue
				}
				if _, duplicate := seen[pair]; duplicate {
					continue
				}
				seen[pair] = struct{}{}
				flat := flattenNamespaceToolName(pair.Namespace, pair.Name, used)
				used[flat] = struct{}{}
				names.byFlat[flat] = pair
				normalized = append(normalized, flattenedNamespaceMemberTool(function, flat, pair.Namespace))
			}
		}
	}
	if len(normalized) == 0 {
		return nil, names
	}
	return normalized, names
}

func namespaceFunctionTools(raw any) (out []map[string]any) {
	switch tools := raw.(type) {
	case []map[string]any:
		return tools
	case []any:
		for _, item := range tools {
			if tool, ok := item.(map[string]any); ok {
				out = append(out, tool)
			}
		}
	}
	return out
}

func namespaceMemberFunction(member map[string]any) map[string]any {
	if len(member) == 0 {
		return nil
	}
	memberType, _ := member["type"].(string)
	if memberType = strings.TrimSpace(memberType); memberType != "" && memberType != "function" {
		return nil
	}
	cloned := maps.Clone(member)
	if memberType == "" {
		cloned["type"] = "function"
	}
	function, _ := normalizeResponsesToolForChat(cloned)["function"].(map[string]any)
	return function
}

func flattenedNamespaceMemberTool(function map[string]any, flat, namespace string) map[string]any {
	flattened := maps.Clone(function)
	flattened["name"] = flat
	if description, _ := flattened["description"].(string); strings.TrimSpace(description) == "" {
		flattened["description"] = "Tools in the " + namespace + " namespace."
	} else {
		flattened["description"] = description + "\n\n(Namespace: " + namespace + ")"
	}
	return map[string]any{"type": "function", "function": flattened}
}
