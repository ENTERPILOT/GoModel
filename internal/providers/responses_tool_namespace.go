package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"strconv"
	"strings"
)

const (
	maxChatToolNameLength   = 64
	namespaceSeparator      = "__"
	namespaceHashFirstGroup = 8
)

// ResponsesToolName identifies a function tool that Responses clients declare
// inside a namespace. Chat Completions has no namespace field, so the pair is
// flattened into one function name for the upstream call.
type ResponsesToolName struct {
	Namespace string
	Name      string
}

// ResponsesToolNameMap is the per-request mapping between flattened Chat
// Completions tool names and the Responses namespace/name pair they came from.
// It is built while translating one request and passed to that request's
// response converter. It holds no global state.
type ResponsesToolNameMap struct {
	byFlat      map[string]ResponsesToolName
	bySource    map[ResponsesToolName]string
	flatSources map[string]struct{}
}

func newResponsesToolNameMap() *ResponsesToolNameMap {
	return &ResponsesToolNameMap{
		byFlat:      make(map[string]ResponsesToolName),
		bySource:    make(map[ResponsesToolName]string),
		flatSources: make(map[string]struct{}),
	}
}

func (m *ResponsesToolNameMap) add(flat string, tool ResponsesToolName) {
	m.byFlat[flat] = tool
	m.bySource[tool] = flat
}

// hasFlatTool reports whether a genuine (non-namespaced) function tool in the
// request already owns this name. Such names are never re-routed to a
// namespace member by a bare name.
func (m *ResponsesToolNameMap) hasFlatTool(name string) bool {
	if m == nil {
		return false
	}
	_, ok := m.flatSources[name]
	return ok
}

// Decode maps a flattened Chat Completions function name back to the Responses
// namespace and original function name. It reports false for names the current
// request did not create, so genuine flat functions stay untouched.
func (m *ResponsesToolNameMap) Decode(flat string) (ResponsesToolName, bool) {
	if m == nil {
		return ResponsesToolName{}, false
	}
	tool, ok := m.byFlat[flat]
	return tool, ok
}

// Encode returns the flattened Chat Completions name for a Responses namespace
// and function name. Namespace members declared in the current request resolve
// to the exact flattened name; other names use the same deterministic base
// scheme so replayed history still matches.
func (m *ResponsesToolNameMap) Encode(namespace, name string) string {
	if m != nil {
		if flat, ok := m.bySource[ResponsesToolName{Namespace: namespace, Name: name}]; ok {
			return flat
		}
	}
	base := namespacedToolNameBase(namespace, name)
	if len(base) <= maxChatToolNameLength {
		return base
	}
	return truncateWithHashSuffix(base, namespace, name, namespaceHashFirstGroup)
}

func namespacedToolNameBase(namespace, name string) string {
	return sanitizeChatToolNamePart(namespace) + namespaceSeparator + sanitizeChatToolNamePart(name)
}

// sanitizeChatToolNamePart keeps the Chat Completions tool-name charset,
// [A-Za-z0-9_-], replacing anything else with '_'.
func sanitizeChatToolNamePart(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func toolNameHash(namespace, name string) string {
	sum := sha256.Sum256([]byte(namespace + "\x00" + name))
	return hex.EncodeToString(sum[:])
}

func truncateWithHashSuffix(base, namespace, name string, hashLength int) string {
	hash := toolNameHash(namespace, name)
	if maxHash := maxChatToolNameLength - len("_"); hashLength > maxHash {
		hashLength = maxHash
	}
	if hashLength > len(hash) {
		hashLength = len(hash)
	}
	suffix := "_" + hash[:hashLength]
	if len(base)+len(suffix) <= maxChatToolNameLength {
		return base + suffix
	}
	keep := maxChatToolNameLength - len(suffix)
	if keep < 0 {
		keep = 0
	}
	if keep > len(base) {
		keep = len(base)
	}
	return base[:keep] + suffix
}

func uniqueFlattenedToolName(base, namespace, name string, used map[string]struct{}) string {
	for length := namespaceHashFirstGroup; length <= maxChatToolNameLength-1; length += namespaceHashFirstGroup {
		candidate := truncateWithHashSuffix(base, namespace, name, length)
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
	hash := toolNameHash(namespace, name)
	for counter := 1; ; counter++ {
		suffix := "_" + hash[:12] + strconv.Itoa(counter)
		keep := maxChatToolNameLength - len(suffix)
		if keep < 0 {
			keep = 0
		}
		if keep > len(base) {
			keep = len(base)
		}
		candidate := base[:keep] + suffix
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
}

// normalizeResponsesToolsForChat converts Responses tools into Chat
// Completions tools. Hosted tools have no chat equivalent and are omitted.
// Namespaced function tools are expanded into flat function tools whose
// namespace and original name are recorded in the returned map.
func normalizeResponsesToolsForChat(tools []map[string]any) ([]map[string]any, *ResponsesToolNameMap) {
	if len(tools) == 0 {
		return nil, nil
	}

	type namespaceMember struct {
		function map[string]any // normalized Responses function object
		pair     ResponsesToolName
	}

	names := newResponsesToolNameMap()
	used := make(map[string]struct{})
	members := make([]namespaceMember, 0)
	seenPairs := make(map[ResponsesToolName]struct{})
	flatCount := 0

	for _, tool := range tools {
		toolType, _ := tool["type"].(string)
		switch strings.TrimSpace(toolType) {
		case "function":
			flatCount++
			if function, ok := normalizeResponsesToolForChat(tool)["function"].(map[string]any); ok {
				if name, _ := function["name"].(string); strings.TrimSpace(name) != "" {
					used[name] = struct{}{}
					names.flatSources[name] = struct{}{}
				}
			}
		case "namespace":
			namespace, _ := tool["name"].(string)
			namespace = strings.TrimSpace(namespace)
			if namespace == "" {
				continue
			}
			for _, rawMember := range namespaceFunctionTools(tool["tools"]) {
				function, ok := namespaceMemberFunction(rawMember)
				if !ok {
					continue
				}
				name, _ := function["name"].(string)
				name = strings.TrimSpace(name)
				if name == "" {
					continue
				}
				pair := ResponsesToolName{Namespace: namespace, Name: name}
				if _, duplicate := seenPairs[pair]; duplicate {
					continue
				}
				seenPairs[pair] = struct{}{}
				members = append(members, namespaceMember{function: function, pair: pair})
			}
		}
	}

	// Group colliding bases so each of them gets a hashed suffix.
	baseCounts := make(map[string]int, len(members))
	for _, member := range members {
		baseCounts[namespacedToolNameBase(member.pair.Namespace, member.pair.Name)]++
	}
	for _, member := range members {
		base := namespacedToolNameBase(member.pair.Namespace, member.pair.Name)
		if baseCounts[base] > 1 || len(base) > maxChatToolNameLength {
			used[base] = struct{}{}
		}
	}
	// Assign each namespace member a flat name.
	flatNames := make(map[ResponsesToolName]string, len(members))
	for _, member := range members {
		base := namespacedToolNameBase(member.pair.Namespace, member.pair.Name)
		var flat string
		if baseCounts[base] > 1 || len(base) > maxChatToolNameLength {
			flat = uniqueFlattenedToolName(base, member.pair.Namespace, member.pair.Name, used)
		} else if _, taken := used[base]; taken {
			flat = uniqueFlattenedToolName(base, member.pair.Namespace, member.pair.Name, used)
		} else {
			flat = base
		}
		used[flat] = struct{}{}
		flatNames[member.pair] = flat
		names.add(flat, member.pair)
	}

	normalized := make([]map[string]any, 0, flatCount+len(members))
	emitted := make(map[ResponsesToolName]struct{}, len(members))
	for _, tool := range tools {
		toolType, _ := tool["type"].(string)
		switch strings.TrimSpace(toolType) {
		case "function":
			normalized = append(normalized, normalizeResponsesToolForChat(tool))
		case "namespace":
			namespace, _ := tool["name"].(string)
			namespace = strings.TrimSpace(namespace)
			if namespace == "" {
				continue
			}
			for _, rawMember := range namespaceFunctionTools(tool["tools"]) {
				function, ok := namespaceMemberFunction(rawMember)
				if !ok {
					continue
				}
				name, _ := function["name"].(string)
				name = strings.TrimSpace(name)
				pair := ResponsesToolName{Namespace: namespace, Name: name}
				flat, ok := flatNames[pair]
				if !ok {
					continue
				}
				if _, done := emitted[pair]; done {
					continue
				}
				emitted[pair] = struct{}{}
				normalized = append(normalized, flattenedNamespaceMemberTool(function, flat, namespace))
			}
		}
	}
	if len(normalized) == 0 {
		return nil, names
	}
	return normalized, names
}

func namespaceFunctionTools(raw any) []map[string]any {
	switch tools := raw.(type) {
	case []any:
		out := make([]map[string]any, 0, len(tools))
		for _, item := range tools {
			if tool, ok := item.(map[string]any); ok {
				out = append(out, tool)
			}
		}
		return out
	case []map[string]any:
		return tools
	default:
		return nil
	}
}

// namespaceMemberFunction returns a normalized Responses function object for a
// namespace member tool. Only function members have a Chat Completions
// equivalent; custom and hosted members are omitted.
func namespaceMemberFunction(member map[string]any) (map[string]any, bool) {
	if len(member) == 0 {
		return nil, false
	}
	cloned := maps.Clone(member)
	memberType, _ := cloned["type"].(string)
	if strings.TrimSpace(memberType) == "" {
		cloned["type"] = "function"
	} else if strings.TrimSpace(memberType) != "function" {
		return nil, false
	}
	normalized := normalizeResponsesToolForChat(cloned)
	function, ok := normalized["function"].(map[string]any)
	return function, ok
}

func flattenedNamespaceMemberTool(function map[string]any, flat, namespace string) map[string]any {
	flattened := maps.Clone(function)
	flattened["name"] = flat
	description, _ := flattened["description"].(string)
	if strings.TrimSpace(description) == "" {
		flattened["description"] = "Tools in the " + namespace + " namespace."
	} else {
		flattened["description"] = description + "\n\n(Namespace: " + namespace + ")"
	}
	return map[string]any{
		"type":     "function",
		"function": flattened,
	}
}
