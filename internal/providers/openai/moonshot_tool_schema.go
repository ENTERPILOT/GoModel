package openai

import (
	"maps"
	"math"
	"math/bits"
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
// with full root and ancestor context. Doing those locally loses constraints
// (such as anyOf branches requiring one of several parent properties, or an
// enum narrowing a $ref). Accordingly, SanitizeMoonshotTools performs only the
// local, context-free node repairs that lite validation rejects or degrades:
//
//   - Boolean schemas in schema positions become {} (true) or {"not": {}} (false),
//     and an explicit null parameters value becomes {}.
//   - Null description fields ("description": null) are dropped.
//   - Draft-07 tuple items (an array of schemas) become a single schema.
//   - Empty enums ("enum": []) are dropped, and enums without a valid MFJS
//     type declaration receive the type implied by their values (or typed
//     anyOf branches when values span incompatible types).

const maxMoonshotSchemaDepth = 64

const (
	typeBitString uint8 = 1 << iota
	typeBitInteger
	typeBitNumber
	typeBitBoolean
	typeBitObject
	typeBitArray
	typeBitNull
)

const scalarTypeMask = typeBitString | typeBitInteger | typeBitNumber | typeBitBoolean

// moonshotTypeOrder defines the deterministic branch order when a mixed-type
// enum is split into typed anyOf alternatives.
var moonshotTypeOrder = [...]struct {
	bit  uint8
	name string
}{
	{typeBitString, "string"},
	{typeBitInteger, "integer"},
	{typeBitNumber, "number"},
	{typeBitBoolean, "boolean"},
	{typeBitObject, "object"},
	{typeBitArray, "array"},
}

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
	repaired, changed := sanitizeMoonshotSubschema(params, extractRootDefs(params), 0)
	if !changed {
		return fn, false
	}
	out := maps.Clone(fn)
	out["parameters"] = repaired
	return out, true
}

type moonshotRootDefs struct {
	defs        map[string]any
	definitions map[string]any
}

func extractRootDefs(params any) moonshotRootDefs {
	root, ok := params.(map[string]any)
	if !ok {
		return moonshotRootDefs{}
	}
	defs, _ := root["$defs"].(map[string]any)
	definitions, _ := root["definitions"].(map[string]any)
	return moonshotRootDefs{defs: defs, definitions: definitions}
}

// refTargetTraits follows local $ref chains (bounded so cycles terminate
// without allocating) and reports whether any definition along the chain
// declares — or will be repaired to declare — "type" or "anyOf". walle rejects
// combining parent "type" with referenced "anyOf", or parent "anyOf" with
// referenced "type".
func (r moonshotRootDefs) refTargetTraits(ref string) (hasType, hasAnyOf bool) {
	const maxHops = 16
	cur := ref
	for range maxHops {
		def := r.lookup(cur)
		if def == nil {
			return hasType, hasAnyOf
		}
		if def["anyOf"] != nil {
			hasAnyOf = true
		}
		if def["type"] != nil {
			hasType = true
		}
		if rawEnum, ok := def["enum"].([]any); ok && len(rawEnum) > 0 {
			rawType, defHasType := def["type"]
			if !defHasType || !isValidMFJSEnumType(rawType) {
				res := classifyMoonshotEnum(rawEnum, rawType, defHasType)
				switch res.outcome {
				case enumOutcomeSingleType:
					hasType = true
				case enumOutcomeSplitAnyOf:
					if def["anyOf"] == nil {
						hasAnyOf = true
					}
				}
			}
		}
		next, ok := def["$ref"].(string)
		if !ok || next == cur {
			return hasType, hasAnyOf
		}
		cur = next
	}
	return true, true
}

func (r moonshotRootDefs) lookup(ref string) map[string]any {
	var target any
	switch {
	case strings.HasPrefix(ref, "#/$defs/"):
		target = r.defs[ref[len("#/$defs/"):]]
	case strings.HasPrefix(ref, "#/definitions/"):
		target = r.definitions[ref[len("#/definitions/"):]]
	}
	def, _ := target.(map[string]any)
	return def
}

func boolSchemaObject(v bool) map[string]any {
	if v {
		return map[string]any{}
	}
	return map[string]any{"not": map[string]any{}}
}

func sanitizeMoonshotSubschema(value any, roots moonshotRootDefs, depth int) (any, bool) {
	switch v := value.(type) {
	case map[string]any:
		return sanitizeMoonshotSchema(v, roots, depth)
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

func sanitizeMoonshotSchema(in map[string]any, roots moonshotRootDefs, depth int) (map[string]any, bool) {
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
		seen++
		repairMoonshotEnum(&e, roots, rawEnum, rawType, hasType)
		if seen == n {
			return e.node, e.changed
		}
	}

	if rawProps, hasProps := in["properties"]; hasProps {
		seen++
		if props, ok := rawProps.(map[string]any); ok {
			if repaired, changed := sanitizeMoonshotSchemaMap(props, roots, depth+1); changed {
				e.set("properties", repaired)
			}
		}
		if seen == n {
			return e.node, e.changed
		}
	}
	if rawItems, hasItems := in["items"]; hasItems {
		seen++
		switch items := rawItems.(type) {
		case map[string]any:
			if repaired, changed := sanitizeMoonshotSchema(items, roots, depth+1); changed {
				e.set("items", repaired)
			}
		case bool:
			e.set("items", boolSchemaObject(items))
		case []any:
			members, _ := sanitizeMoonshotSchemaList(items, roots, depth+1)
			switch len(members) {
			case 0:
				e.drop("items")
			case 1:
				e.set("items", members[0])
			default:
				e.set("items", map[string]any{"anyOf": members})
			}
		}
		if seen == n {
			return e.node, e.changed
		}
	}
	if rawAnyOf, hasAnyOf := in["anyOf"]; hasAnyOf {
		seen++
		if branches, ok := rawAnyOf.([]any); ok {
			if repaired, changed := sanitizeMoonshotSchemaList(branches, roots, depth+1); changed {
				e.set("anyOf", repaired)
			}
		}
		if seen == n {
			return e.node, e.changed
		}
	}
	if rawAdd, hasAdd := in["additionalProperties"]; hasAdd {
		seen++
		if add, ok := rawAdd.(map[string]any); ok {
			if repaired, changed := sanitizeMoonshotSchema(add, roots, depth+1); changed {
				e.set("additionalProperties", repaired)
			}
		}
		if seen == n {
			return e.node, e.changed
		}
	}
	if rawDefs, hasDefs := in["$defs"]; hasDefs {
		seen++
		if defs, ok := rawDefs.(map[string]any); ok {
			if repaired, changed := sanitizeMoonshotSchemaMap(defs, roots, depth+1); changed {
				e.set("$defs", repaired)
			}
		}
		if seen == n {
			return e.node, e.changed
		}
	}
	if definitions, ok := in["definitions"].(map[string]any); ok {
		if repaired, changed := sanitizeMoonshotSchemaMap(definitions, roots, depth+1); changed {
			e.set("definitions", repaired)
		}
	}
	return e.node, e.changed
}

func sanitizeMoonshotSchemaMap(members map[string]any, roots moonshotRootDefs, depth int) (map[string]any, bool) {
	var out map[string]any
	for name, member := range members {
		repaired, changed := sanitizeMoonshotSubschema(member, roots, depth)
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

func sanitizeMoonshotSchemaList(members []any, roots moonshotRootDefs, depth int) ([]any, bool) {
	var out []any
	for i, member := range members {
		repaired, changed := sanitizeMoonshotSubschema(member, roots, depth)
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

type enumOutcome uint8

const (
	enumOutcomeLeaveAlone enumOutcome = iota
	enumOutcomeContradiction
	enumOutcomeSingleType
	enumOutcomeSplitAnyOf
)

type enumClassification struct {
	outcome      enumOutcome
	declaredMask uint8
	seenMask     uint8
	nonNullMask  uint8
	nonNullCount int
	nullable     bool
	kept         int
}

func classifyMoonshotEnum(values []any, rawType any, hasType bool) enumClassification {
	var declaredMask uint8
	if hasType {
		var valid bool
		declaredMask, valid = parseDeclaredTypeMask(rawType)
		if !valid {
			return enumClassification{outcome: enumOutcomeLeaveAlone}
		}
	}
	var seenMask uint8
	kept := 0
	for _, v := range values {
		bit := enumValueBit(v)
		if bit == 0 {
			return enumClassification{outcome: enumOutcomeLeaveAlone}
		}
		if hasType && !bitAllowedByDeclared(bit, declaredMask) {
			continue
		}
		seenMask |= bit
		kept++
	}
	if kept == 0 {
		return enumClassification{outcome: enumOutcomeContradiction}
	}
	if seenMask&(typeBitInteger|typeBitNumber) == (typeBitInteger | typeBitNumber) {
		seenMask &^= typeBitInteger
	}
	nullable := seenMask&typeBitNull != 0
	nonNullMask := seenMask &^ typeBitNull
	nonNullCount := bits.OnesCount8(nonNullMask)
	outcome := enumOutcomeSplitAnyOf
	if nonNullCount == 0 || (nonNullCount == 1 && (!nullable || nonNullMask&scalarTypeMask != 0)) {
		outcome = enumOutcomeSingleType
	}
	return enumClassification{
		outcome:      outcome,
		declaredMask: declaredMask,
		seenMask:     seenMask,
		nonNullMask:  nonNullMask,
		nonNullCount: nonNullCount,
		nullable:     nullable,
		kept:         kept,
	}
}

func repairMoonshotEnum(e *moonshotSchemaEdit, roots moonshotRootDefs, rawEnum, rawType any, hasType bool) {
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

	var refHasType, refHasAnyOf bool
	if ref, ok := e.node["$ref"].(string); ok {
		refHasType, refHasAnyOf = roots.refTargetTraits(ref)
		if !hasType && refHasAnyOf {
			return
		}
	}

	c := classifyMoonshotEnum(values, rawType, hasType)
	switch c.outcome {
	case enumOutcomeLeaveAlone:
		return
	case enumOutcomeContradiction:
		// Every enum literal contradicts the declared type list; preserve the
		// empty intersection rather than widening to the declared types.
		e.drop("enum")
		e.drop("type")
		e.set("not", map[string]any{})
		return
	case enumOutcomeSingleType:
		if c.kept != len(values) {
			e.set("enum", filterEnumValues(values, c.declaredMask))
		}
		if c.nonNullCount == 0 {
			e.set("type", "null")
			return
		}
		name := singleTypeName(c.nonNullMask)
		if !c.nullable {
			e.set("type", name)
		} else {
			e.set("type", []any{name, "null"})
		}
		return
	}

	// Values span several types (or object/array + null), which MFJS only
	// accepts as separate typed anyOf branches. Do not clobber an existing
	// anyOf, or introduce sibling anyOf beside a $ref whose target carries
	// type or anyOf.
	if e.node["anyOf"] != nil || refHasType || refHasAnyOf {
		return
	}
	hasFractional := c.seenMask&typeBitNumber != 0
	branches := make([]any, 0, c.nonNullCount+1)
	for _, entry := range moonshotTypeOrder {
		if c.nonNullMask&entry.bit == 0 {
			continue
		}
		var group []any
		for _, v := range values {
			bit := enumValueBit(v)
			if hasType && !bitAllowedByDeclared(bit, c.declaredMask) {
				continue
			}
			if hasFractional && bit == typeBitInteger {
				bit = typeBitNumber
			}
			if bit == entry.bit {
				group = append(group, v)
			}
		}
		branches = append(branches, map[string]any{"type": entry.name, "enum": group})
	}
	if c.nullable {
		branches = append(branches, map[string]any{"type": "null"})
	}
	e.set("anyOf", branches)
	e.drop("enum")
	e.drop("type")
}

func filterEnumValues(values []any, declaredMask uint8) []any {
	out := make([]any, 0, len(values))
	for _, v := range values {
		if bitAllowedByDeclared(enumValueBit(v), declaredMask) {
			out = append(out, v)
		}
	}
	return out
}

func bitAllowedByDeclared(bit, declaredMask uint8) bool {
	if declaredMask&bit != 0 {
		return true
	}
	return bit == typeBitInteger && declaredMask&typeBitNumber != 0
}

func isValidMFJSEnumType(declared any) bool {
	switch t := declared.(type) {
	case string:
		return typeNameBit(t) != 0
	case []any:
		switch len(t) {
		case 1:
			s, ok := t[0].(string)
			return ok && typeNameBit(s) != 0
		case 2:
			a, okA := t[0].(string)
			b, okB := t[1].(string)
			if !okA || !okB || a == b {
				return false
			}
			bitA, bitB := typeNameBit(a), typeNameBit(b)
			return (bitA == typeBitNull && bitB&scalarTypeMask != 0) ||
				(bitB == typeBitNull && bitA&scalarTypeMask != 0)
		}
	}
	return false
}

func parseDeclaredTypeMask(declared any) (uint8, bool) {
	list, ok := declared.([]any)
	if !ok || len(list) == 0 {
		return 0, false
	}
	var mask uint8
	for _, item := range list {
		name, ok := item.(string)
		if !ok {
			return 0, false
		}
		bit := typeNameBit(name)
		if bit == 0 {
			return 0, false
		}
		mask |= bit
	}
	return mask, true
}

func typeNameBit(name string) uint8 {
	switch name {
	case "string":
		return typeBitString
	case "integer":
		return typeBitInteger
	case "number":
		return typeBitNumber
	case "boolean":
		return typeBitBoolean
	case "object":
		return typeBitObject
	case "array":
		return typeBitArray
	case "null":
		return typeBitNull
	default:
		return 0
	}
}

func singleTypeName(bit uint8) string {
	for _, entry := range moonshotTypeOrder {
		if entry.bit == bit {
			return entry.name
		}
	}
	return "null"
}

func enumValueBit(value any) uint8 {
	switch v := value.(type) {
	case nil:
		return typeBitNull
	case string:
		return typeBitString
	case bool:
		return typeBitBoolean
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0
		}
		if v == math.Trunc(v) {
			return typeBitInteger
		}
		return typeBitNumber
	case int, int64:
		return typeBitInteger
	case json.Number:
		if _, err := v.Int64(); err == nil {
			return typeBitInteger
		}
		if _, err := v.Float64(); err == nil {
			return typeBitNumber
		}
		return 0
	case map[string]any:
		return typeBitObject
	case []any:
		return typeBitArray
	default:
		return 0
	}
}
