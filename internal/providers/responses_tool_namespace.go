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
// Entries in byFlat with an empty Namespace mark genuine flat tools so
// namespace aliases and replayed calls avoid their names. Declared tools are
// tracked separately so tool_choice resolution is independent of history replay.
type ResponsesToolNameMap struct {
	byFlat            map[string]ResponsesToolName
	byName            map[ResponsesToolName]string
	declaredFlat      map[string]struct{}
	declaredNamespace map[ResponsesToolName]string
}

func newResponsesToolNameMap() *ResponsesToolNameMap {
	return &ResponsesToolNameMap{
		byFlat:            map[string]ResponsesToolName{},
		byName:            map[ResponsesToolName]string{},
		declaredFlat:      map[string]struct{}{},
		declaredNamespace: map[ResponsesToolName]string{},
	}
}

func (m *ResponsesToolNameMap) reserveFlat(name string) {
	if m == nil || strings.TrimSpace(name) == "" {
		return
	}
	if _, exists := m.byFlat[name]; exists {
		return
	}
	source := ResponsesToolName{Name: name}
	m.byFlat[name] = source
	m.byName[source] = name
}

func (m *ResponsesToolNameMap) declareFlat(name string) {
	m.reserveFlat(name)
	m.declaredFlat[name] = struct{}{}
}

func (m *ResponsesToolNameMap) declareNamespace(namespace, name string) string {
	flat := m.addNamespace(namespace, name)
	m.declaredNamespace[ResponsesToolName{Namespace: namespace, Name: name}] = flat
	return flat
}

func (m *ResponsesToolNameMap) addNamespace(namespace, name string) string {
	source := ResponsesToolName{Namespace: namespace, Name: name}
	if flat, ok := m.byName[source]; ok {
		return flat
	}
	flat := flattenNamespaceToolName(namespace, name, m.byFlat)
	m.byFlat[flat] = source
	m.byName[source] = flat
	return flat
}

// Decode restores the original Responses namespace and name for a flattened
// Chat tool call. Genuine flat tools return ok=false.
func (m *ResponsesToolNameMap) Decode(flat string) (ResponsesToolName, bool) {
	if m == nil {
		return ResponsesToolName{}, false
	}
	tool, ok := m.byFlat[flat]
	return tool, ok && tool.Namespace != ""
}

func (m *ResponsesToolNameMap) encode(namespace, name string) string {
	if strings.TrimSpace(namespace) == "" {
		m.reserveFlat(name)
		return name
	}
	namespace, name = strings.TrimSpace(namespace), strings.TrimSpace(name)
	if m == nil {
		return flattenNamespaceToolName(namespace, name, nil)
	}
	return m.addNamespace(namespace, name)
}

// resolveChoice maps a declared flat or namespaced tool selection to its Chat
// tool name. Bare names prefer an exact or trimmed declared flat tool and
// otherwise match only when a single declared namespace owns that member name.
func (m *ResponsesToolNameMap) resolveChoice(namespace, name string) (string, bool) {
	if m == nil {
		return "", false
	}
	rawName := name
	namespace, name = strings.TrimSpace(namespace), strings.TrimSpace(name)
	if namespace == "" {
		if _, ok := m.declaredFlat[rawName]; ok {
			return rawName, true
		}
		if _, ok := m.declaredFlat[name]; ok {
			return name, true
		}
	}
	if name == "" {
		return "", false
	}
	if namespace != "" {
		flat, ok := m.declaredNamespace[ResponsesToolName{Namespace: namespace, Name: name}]
		return flat, ok
	}
	match := ""
	for source, flat := range m.declaredNamespace {
		if source.Name != name {
			continue
		}
		if match != "" {
			return "", false
		}
		match = flat
	}
	return match, match != ""
}

func flattenNamespaceToolName(namespace, name string, used map[string]ResponsesToolName) string {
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
		candidate := base[:min(len(base), maxChatToolNameLength-len(suffix))]
		if _, taken := used[candidate+suffix]; !taken {
			return candidate + suffix
		}
	}
}

// sanitizeChatToolNamePart keeps [A-Za-z0-9_-], replacing anything else.
func sanitizeChatToolNamePart(value string) string {
	return strings.Map(func(r rune) rune {
		if r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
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
	if len(candidates) > 0 {
		return candidates[0]
	}
	return nil
}

func responsesToolCallName(flat string, toolNames *ResponsesToolNameMap) (name, namespace string) {
	if decoded, ok := toolNames.Decode(flat); ok {
		return decoded.Name, decoded.Namespace
	}
	return flat, ""
}

func trimmedString(values map[string]any, key string) string {
	value, _ := values[key].(string)
	return strings.TrimSpace(value)
}

// normalizeResponsesToolsForChat expands namespaces and omits hosted tools.
// A non-nil names map may carry names reserved before tool expansion.
func normalizeResponsesToolsForChat(tools []map[string]any, names *ResponsesToolNameMap) ([]map[string]any, *ResponsesToolNameMap) {
	if len(tools) == 0 {
		return nil, names
	}
	if names == nil {
		names = newResponsesToolNameMap()
	}
	flatTools := make([]map[string]any, len(tools))
	for i, tool := range tools {
		if trimmedString(tool, "type") != "function" {
			continue
		}
		normalizedTool := normalizeResponsesToolForChat(tool)
		flatTools[i] = normalizedTool
		function, _ := normalizedTool["function"].(map[string]any)
		if name, _ := function["name"].(string); strings.TrimSpace(name) != "" {
			names.declareFlat(name)
		}
	}

	normalized := make([]map[string]any, 0, len(tools))
	seen := make(map[ResponsesToolName]struct{})
	for i, tool := range tools {
		switch trimmedString(tool, "type") {
		case "function":
			normalized = append(normalized, flatTools[i])
		case "namespace":
			namespace := trimmedString(tool, "name")
			namespaceDescription := trimmedString(tool, "description")
			for _, rawMember := range namespaceFunctionTools(tool["tools"]) {
				function := namespaceMemberFunction(rawMember)
				if function == nil {
					continue
				}
				pair := ResponsesToolName{Namespace: namespace, Name: trimmedString(function, "name")}
				if pair.Namespace == "" || pair.Name == "" {
					continue
				}
				if _, duplicate := seen[pair]; duplicate {
					continue
				}
				seen[pair] = struct{}{}
				flat := names.declareNamespace(pair.Namespace, pair.Name)
				normalized = append(normalized, flattenedNamespaceMemberTool(function, flat, pair.Namespace, namespaceDescription))
			}
		}
	}
	if len(normalized) == 0 {
		return nil, names
	}
	return normalized, names
}

func namespaceFunctionTools(raw any) (out []map[string]any) {
	if tools, ok := raw.([]map[string]any); ok {
		return tools
	}
	items, _ := raw.([]any)
	out = make([]map[string]any, 0, len(items))
	for _, item := range items {
		if tool, ok := item.(map[string]any); ok {
			out = append(out, tool)
		}
	}
	return out
}

func namespaceMemberFunction(member map[string]any) map[string]any {
	if len(member) == 0 {
		return nil
	}
	cloned := maps.Clone(member)
	if rawType, ok := cloned["type"]; ok {
		memberType, ok := rawType.(string)
		if !ok {
			return nil
		}
		if memberType = strings.TrimSpace(memberType); memberType != "" && memberType != "function" {
			return nil
		}
	}
	cloned["type"] = "function"
	function, _ := normalizeResponsesToolForChat(cloned)["function"].(map[string]any)
	return function
}

func flattenedNamespaceMemberTool(function map[string]any, flat, namespace, namespaceDescription string) map[string]any {
	flattened := maps.Clone(function)
	flattened["name"] = flat
	parts := make([]string, 0, 3)
	memberDescription := trimmedString(flattened, "description")
	if memberDescription != "" {
		parts = append(parts, memberDescription)
	}
	if namespaceDescription != "" && namespaceDescription != memberDescription {
		parts = append(parts, namespaceDescription)
	}
	if len(parts) == 0 {
		flattened["description"] = "Tools in the " + namespace + " namespace."
	} else {
		flattened["description"] = strings.Join(append(parts, "(Namespace: "+namespace+")"), "\n\n")
	}
	return map[string]any{"type": "function", "function": flattened}
}
