package openai

import (
	"maps"
	"math"
	"net/url"
	"slices"
	"strings"

	"github.com/goccy/go-json"
)

// Moonshot and Kimi endpoints validate every tool's parameters against
// Moonshot Flavored JSON Schema (MFJS, github.com/MoonshotAI/walle at level
// lite) and reject the entire request with HTTP 400 when one tool schema uses
// a construct outside that subset.
//
// Server-side canonicalization in walle (>= v0.1.15) already handles
// context-dependent normalization — distributing outer keywords into anyOf
// branches, inlining $ref siblings, and pruning undeclared required names —
// with full root and ancestor context. SanitizeMoonshotTools performs only the
// local, context-free node repairs that lite validation rejects or degrades:
//
//   - Boolean schemas in traversed schema positions become {} (true) or
//     {"not": {}} (false), and an explicit null parameters value becomes {}.
//   - Null description fields ("description": null) are dropped.
//   - Draft-07 tuple items (an array of schemas) become a single schema.
//   - Empty enums ("enum": []) are dropped, and enums without a valid MFJS
//     type declaration (excluding $ref nodes) receive the type implied by their
//     values, or typed anyOf branches when values span incompatible types.

const maxMoonshotSchemaDepth = 64

var enumTypeOrder = [...]string{"string", "integer", "number", "boolean", "object", "array"}

// isMoonshotBaseURL reports whether rawURL targets a Moonshot or Kimi API host.
func isMoonshotBaseURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, domain := range [...]string{"moonshot.ai", "moonshot.cn", "kimi.ai", "kimi.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// SanitizeMoonshotTools adapts function tool parameter schemas to MFJS without
// mutating tools. When no schema requires a change, it returns (tools, false)
// with zero heap allocations.
func SanitizeMoonshotTools(tools []map[string]any) ([]map[string]any, bool) {
	if len(tools) == 0 {
		return tools, false
	}
	var out []map[string]any
	for i, tool := range tools {
		repaired, changed := sanitizeMoonshotTool(tool)
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(tools)
		}
		out[i] = repaired
	}
	if out == nil {
		return tools, false
	}
	return out, true
}

func sanitizeMoonshotTool(tool map[string]any) (map[string]any, bool) {
	if len(tool) == 0 {
		return tool, false
	}
	if fn, ok := tool["function"].(map[string]any); ok {
		repaired, changed := sanitizeMoonshotParameters(fn)
		if !changed {
			return tool, false
		}
		out := maps.Clone(tool)
		out["function"] = repaired
		return out, true
	}
	if nested, ok := tool["tools"].([]any); ok {
		var outList []any
		for i, item := range nested {
			sub, ok := item.(map[string]any)
			if !ok {
				continue
			}
			repaired, changed := sanitizeMoonshotTool(sub)
			if !changed {
				continue
			}
			if outList == nil {
				outList = slices.Clone(nested)
			}
			outList[i] = repaired
		}
		if outList == nil {
			return tool, false
		}
		out := maps.Clone(tool)
		out["tools"] = outList
		return out, true
	}
	if toolType, _ := tool["type"].(string); toolType == "" || toolType == "function" {
		return sanitizeMoonshotParameters(tool)
	}
	return tool, false
}

func sanitizeMoonshotParameters(fn map[string]any) (map[string]any, bool) {
	params, exists := fn["parameters"]
	if !exists {
		return fn, false
	}
	if params == nil {
		out := maps.Clone(fn)
		out["parameters"] = map[string]any{}
		return out, true
	}
	repaired, changed := sanitizeMoonshotSubschema(params, 0)
	if !changed {
		return fn, false
	}
	out := maps.Clone(fn)
	out["parameters"] = repaired
	return out, true
}

func boolSchemaObject(v bool) map[string]any {
	if v {
		return map[string]any{}
	}
	return map[string]any{"not": map[string]any{}}
}

func sanitizeMoonshotSubschema(value any, depth int) (any, bool) {
	switch v := value.(type) {
	case map[string]any:
		return sanitizeMoonshotSchema(v, depth)
	case bool:
		return boolSchemaObject(v), true
	default:
		return value, false
	}
}

type moonshotSchemaEdit struct {
	node    map[string]any
	changed bool
}

func (e *moonshotSchemaEdit) set(key string, value any) {
	if !e.changed {
		e.node = maps.Clone(e.node)
		e.changed = true
	}
	e.node[key] = value
}

func (e *moonshotSchemaEdit) drop(key string) {
	if _, ok := e.node[key]; ok {
		if !e.changed {
			e.node = maps.Clone(e.node)
			e.changed = true
		}
		delete(e.node, key)
	}
}

func sanitizeMoonshotSchema(in map[string]any, depth int) (map[string]any, bool) {
	n := len(in)
	if n == 0 || depth > maxMoonshotSchemaDepth {
		return in, false
	}
	e := moonshotSchemaEdit{node: in}

	// Fast path for common leaf schemas such as {"type":"string"} or
	// {"type":"string","description":"..."}: once every key in the map is
	// accounted for, none of the container or enum keywords below can exist.
	seen := 0
	rawType, hasType := in["type"]
	if hasType {
		seen++
		if seen == n {
			return in, false
		}
	}
	if desc, hasDesc := in["description"]; hasDesc {
		seen++
		if desc == nil {
			e.drop("description")
		}
		if seen == n {
			return e.node, e.changed
		}
	}
	if rawEnum, hasEnum := in["enum"]; hasEnum {
		repairMoonshotEnum(&e, rawEnum, rawType, hasType)
	}
	for _, key := range [...]string{"properties", "$defs", "definitions"} {
		if m, ok := in[key].(map[string]any); ok {
			if repaired, changed := sanitizeMoonshotSchemaMap(m, depth+1); changed {
				e.set(key, repaired)
			}
		}
	}
	if branches, ok := in["anyOf"].([]any); ok {
		if repaired, changed := sanitizeMoonshotSchemaList(branches, depth+1); changed {
			e.set("anyOf", repaired)
		}
	}
	if add, ok := in["additionalProperties"].(map[string]any); ok {
		if repaired, changed := sanitizeMoonshotSchema(add, depth+1); changed {
			e.set("additionalProperties", repaired)
		}
	}
	if rawItems, hasItems := in["items"]; hasItems {
		switch items := rawItems.(type) {
		case map[string]any:
			if repaired, changed := sanitizeMoonshotSchema(items, depth+1); changed {
				e.set("items", repaired)
			}
		case bool:
			e.set("items", boolSchemaObject(items))
		case []any:
			members, _ := sanitizeMoonshotSchemaList(items, depth+1)
			switch len(members) {
			case 0:
				e.drop("items")
			case 1:
				e.set("items", members[0])
			default:
				e.set("items", map[string]any{"anyOf": members})
			}
		}
	}
	return e.node, e.changed
}

func sanitizeMoonshotSchemaMap(members map[string]any, depth int) (map[string]any, bool) {
	var out map[string]any
	for name, member := range members {
		repaired, changed := sanitizeMoonshotSubschema(member, depth)
		if !changed {
			continue
		}
		if out == nil {
			out = maps.Clone(members)
		}
		out[name] = repaired
	}
	if out == nil {
		return members, false
	}
	return out, true
}

func sanitizeMoonshotSchemaList(members []any, depth int) ([]any, bool) {
	var out []any
	for i, member := range members {
		repaired, changed := sanitizeMoonshotSubschema(member, depth)
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(members)
		}
		out[i] = repaired
	}
	if out == nil {
		return members, false
	}
	return out, true
}

func repairMoonshotEnum(e *moonshotSchemaEdit, rawEnum, rawType any, hasType bool) {
	values, ok := rawEnum.([]any)
	if !ok {
		return
	}
	if len(values) == 0 {
		e.drop("enum")
		return
	}
	if hasType && isValidMFJSEnumType(rawType) {
		return
	}
	// Leave enums beside $ref to server-side canonicalization so we never
	// emit a sibling type or anyOf that conflicts with the referenced schema.
	if _, hasRef := e.node["$ref"]; hasRef {
		return
	}

	var declared []string
	if hasType {
		list, ok := rawType.([]any)
		if !ok || len(list) == 0 {
			return
		}
		declared = make([]string, 0, len(list))
		for _, item := range list {
			name, ok := item.(string)
			if !ok || !isJSONType(name) {
				return
			}
			declared = append(declared, name)
		}
	}

	byType := map[string][]any{}
	kept, fractional := 0, false
	var filtered []any
	for _, v := range values {
		kind := enumValueType(v)
		if kind == "" {
			return
		}
		if hasType && !slices.Contains(declared, kind) && (kind != "integer" || !slices.Contains(declared, "number")) {
			continue
		}
		if hasType {
			filtered = append(filtered, v)
		}
		if kind == "integer" || kind == "number" {
			fractional = fractional || kind == "number"
			kind = "number"
		}
		byType[kind] = append(byType[kind], v)
		kept++
	}
	if kept == 0 {
		e.drop("enum")
		e.drop("type")
		e.set("not", map[string]any{})
		return
	}
	if nums, ok := byType["number"]; ok && !fractional {
		byType["integer"] = nums
		delete(byType, "number")
	}

	var types []string
	for _, name := range enumTypeOrder {
		if byType[name] != nil {
			types = append(types, name)
		}
	}
	nullable := byType["null"] != nil
	composite := slices.Contains(types, "object") || slices.Contains(types, "array")

	if len(types) > 1 || (nullable && composite) {
		if e.node["anyOf"] != nil {
			return
		}
		branches := make([]any, 0, len(types)+1)
		for _, name := range types {
			branches = append(branches, map[string]any{"type": name, "enum": byType[name]})
		}
		if nullable {
			branches = append(branches, map[string]any{"type": "null"})
		}
		e.set("anyOf", branches)
		e.drop("enum")
		e.drop("type")
		return
	}

	if hasType && kept != len(values) {
		e.set("enum", filtered)
	}
	switch {
	case len(types) == 0:
		e.set("type", "null")
	case !nullable:
		e.set("type", types[0])
	default:
		e.set("type", []any{types[0], "null"})
	}
}

func isValidMFJSEnumType(declared any) bool {
	switch t := declared.(type) {
	case string:
		return isJSONType(t)
	case []any:
		switch len(t) {
		case 1:
			s, ok := t[0].(string)
			return ok && isJSONType(s)
		case 2:
			a, okA := t[0].(string)
			b, okB := t[1].(string)
			if !okA || !okB || a == b {
				return false
			}
			return (a == "null" && isScalarEnumType(b)) || (b == "null" && isScalarEnumType(a))
		}
	}
	return false
}

func isJSONType(name string) bool {
	switch name {
	case "string", "integer", "number", "boolean", "object", "array", "null":
		return true
	}
	return false
}

func isScalarEnumType(name string) bool {
	switch name {
	case "string", "integer", "number", "boolean":
		return true
	}
	return false
}

func enumValueType(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return ""
		}
		if v == math.Trunc(v) {
			return "integer"
		}
		return "number"
	case int, int64:
		return "integer"
	case json.Number:
		if _, err := v.Int64(); err == nil {
			return "integer"
		}
		if _, err := v.Float64(); err == nil {
			return "number"
		}
		return ""
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		return ""
	}
}
