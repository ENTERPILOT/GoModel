package geminiapi

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-json"
)

// jsonSchemaFromGemini converts a Gemini Schema (function parameters,
// responseSchema) into JSON Schema. Gemini's Schema is an OpenAPI 3.0 subset
// that differs from JSON Schema in ways the SDKs rely on: type names are
// upper-case enum values ("OBJECT", "STRING"), a nullable value is marked
// with nullable: true instead of a "null" type (or a null alternative, or a
// null enum value), propertyOrdering has no JSON
// Schema counterpart, and keywords may arrive in snake_case (the Python SDK
// sends property_ordering). Providers that validate schemas strictly reject
// each of these, so they are normalized; every other keyword is already JSON
// Schema and is kept as it is.
//
// propertyOrdering is not lost: the properties are written in the order it
// lists them, which is the order a model answers in (Gemini follows the order
// of a JSON Schema's properties, and the SDKs send a pydantic model's fields
// through propertyOrdering).
func orderedJSONSchemaFromGemini(raw json.RawMessage) (json.RawMessage, error) {
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return nil, fmt.Errorf("must be a schema object")
	}
	convertSchema(schema)
	var out bytes.Buffer
	if err := writeOrderedSchema(&out, schema); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// jsonSchemaFromGemini is orderedJSONSchemaFromGemini decoded, for function
// parameters, which providers read as a decoded object.
func jsonSchemaFromGemini(raw json.RawMessage) (map[string]any, error) {
	ordered, err := orderedJSONSchemaFromGemini(raw)
	if err != nil {
		return nil, err
	}
	var schema map[string]any
	if err := json.Unmarshal(ordered, &schema); err != nil {
		return nil, err
	}
	return schema, nil
}

// writeOrderedSchema encodes a converted schema value. An object's keys are
// sorted, as encoding a map sorts them, except for the members of
// "properties", which follow the schema's propertyOrdering; the
// propertyOrdering keyword itself is left out.
func writeOrderedSchema(out *bytes.Buffer, value any) error {
	switch v := value.(type) {
	case map[string]any:
		order, _ := v["propertyOrdering"].([]any)
		first := true
		out.WriteByte('{')
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if key == "propertyOrdering" {
				continue
			}
			member := v[key]
			if properties, ok := member.(map[string]any); ok && key == "properties" {
				member = orderedProperties{properties: properties, order: order}
			}
			if err := writeSchemaMember(out, &first, key, member); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	case orderedProperties:
		first := true
		written := make(map[string]struct{}, len(v.properties))
		out.WriteByte('{')
		for _, name := range v.order {
			key, _ := name.(string)
			property, listed := v.properties[key]
			if _, repeated := written[key]; !listed || repeated {
				continue
			}
			written[key] = struct{}{}
			if err := writeSchemaMember(out, &first, key, property); err != nil {
				return err
			}
		}
		for _, key := range slices.Sorted(maps.Keys(v.properties)) {
			if _, done := written[key]; done {
				continue
			}
			if err := writeSchemaMember(out, &first, key, v.properties[key]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	case []any:
		out.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeOrderedSchema(out, item); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return err
		}
		out.Write(encoded)
	}
	return nil
}

// orderedProperties is a schema's "properties" object with the order its
// members are written in.
type orderedProperties struct {
	properties map[string]any
	order      []any
}

func writeSchemaMember(out *bytes.Buffer, first *bool, key string, value any) error {
	name, err := json.Marshal(key)
	if err != nil {
		return err
	}
	if !*first {
		out.WriteByte(',')
	}
	*first = false
	out.Write(name)
	out.WriteByte(':')
	return writeOrderedSchema(out, value)
}

// snakeSchemaKeywords maps the snake_case spelling of a Schema keyword onto
// its JSON Schema name. Property names are client data and are never renamed:
// only the keywords of a schema object are.
var snakeSchemaKeywords = map[string]string{
	"any_of":            "anyOf",
	"max_items":         "maxItems",
	"min_items":         "minItems",
	"max_length":        "maxLength",
	"min_length":        "minLength",
	"max_properties":    "maxProperties",
	"min_properties":    "minProperties",
	"property_ordering": "propertyOrdering",
}

// countSchemaKeywords are the Schema keywords Gemini types as int64.
var countSchemaKeywords = []string{"maxItems", "minItems", "maxLength", "minLength", "maxProperties", "minProperties"}

func convertSchema(schema map[string]any) {
	for snake, camel := range snakeSchemaKeywords {
		if value, ok := schema[snake]; ok {
			delete(schema, snake)
			if _, exists := schema[camel]; !exists {
				schema[camel] = value
			}
		}
	}
	// Gemini's REST shape carries these int64 limits as strings, which the
	// Go SDK sends; JSON Schema wants numbers.
	for _, limit := range countSchemaKeywords {
		if quoted, ok := schema[limit].(string); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(quoted), 10, 64); err == nil {
				schema[limit] = n
			}
		}
	}
	nullable, _ := schema["nullable"].(bool)
	delete(schema, "nullable")
	anyOf, hasAnyOf := schema["anyOf"].([]any)
	if schemaType, ok := schema["type"].(string); ok {
		schemaType = strings.ToLower(schemaType)
		if nullable && schemaType != "null" {
			schema["type"] = []any{schemaType, "null"}
		} else {
			schema["type"] = schemaType
		}
	} else if nullable && hasAnyOf {
		// Without a type of its own, the schema is nullable through one more
		// alternative.
		anyOf = append(anyOf, map[string]any{"type": "null"})
		schema["anyOf"] = anyOf
	}
	// An enum lists every allowed value, so a nullable one must list null.
	if enum, ok := schema["enum"].([]any); ok && nullable && !slices.ContainsFunc(enum, func(value any) bool { return value == nil }) {
		schema["enum"] = append(enum, nil)
	}
	if properties, ok := schema["properties"].(map[string]any); ok {
		for _, property := range properties {
			convertSubschema(property)
		}
	}
	convertSubschema(schema["items"])
	for _, option := range anyOf {
		convertSubschema(option)
	}
}

func convertSubschema(value any) {
	if schema, ok := value.(map[string]any); ok {
		convertSchema(schema)
	}
}
