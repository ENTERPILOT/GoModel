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
	schema, err := decodeSchemaObject(raw)
	if err != nil || schema == nil {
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
	schema, err := decodeSchemaObject(ordered)
	if err != nil {
		return nil, err
	}
	return plainNumbers(schema).(map[string]any), nil
}

// decodeSchemaObject decodes a schema with its numbers kept as written, so an
// integer bound above 2^53 is not rounded.
func decodeSchemaObject(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var schema map[string]any
	if err := decoder.Decode(&schema); err != nil {
		return nil, err
	}
	return schema, nil
}

// maxExactFloatInt is the largest integer below which a float64 holds every
// integer exactly.
const maxExactFloatInt = 1 << 53

// plainNumbers replaces the json.Number values of a decoded schema with the
// float64 a plain decode yields, which is what code reading a schema expects,
// except for an integer a float64 cannot hold: that one stays an int64.
func plainNumbers(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, member := range v {
			v[key] = plainNumbers(member)
		}
	case []any:
		for i, item := range v {
			v[i] = plainNumbers(item)
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && (n > maxExactFloatInt || n < -maxExactFloatInt) {
			return n
		}
		if f, err := v.Float64(); err == nil {
			return f
		}
	}
	return value
}

// writeOrderedSchema encodes a converted schema. Its keys are sorted, as
// encoding a map sorts them, except for the members of "properties", which
// follow the schema's propertyOrdering; the propertyOrdering keyword itself is
// left out. Only the keywords that hold schemas (properties, items, anyOf) are
// written this way: any other value, such as a default or an example, is data
// and is encoded as it is.
func writeOrderedSchema(out *bytes.Buffer, schema map[string]any) error {
	order, _ := schema["propertyOrdering"].([]any)
	first := true
	out.WriteByte('{')
	for _, key := range slices.Sorted(maps.Keys(schema)) {
		if key == "propertyOrdering" {
			continue
		}
		if err := writeMemberName(out, &first, key); err != nil {
			return err
		}
		var err error
		switch member := schema[key].(type) {
		case map[string]any:
			switch key {
			case "properties":
				err = writeOrderedProperties(out, member, order)
			case "items":
				err = writeOrderedSchema(out, member)
			default:
				err = writeJSON(out, member)
			}
		case []any:
			if key == "anyOf" {
				err = writeSchemaList(out, member)
			} else {
				err = writeJSON(out, member)
			}
		default:
			err = writeJSON(out, member)
		}
		if err != nil {
			return err
		}
	}
	out.WriteByte('}')
	return nil
}

// writeOrderedProperties writes a "properties" object: the properties order
// lists first, in that order, then the rest sorted.
func writeOrderedProperties(out *bytes.Buffer, properties map[string]any, order []any) error {
	names := make([]string, 0, len(properties))
	written := make(map[string]struct{}, len(properties))
	for _, name := range order {
		key, _ := name.(string)
		if _, listed := properties[key]; !listed {
			continue
		}
		if _, repeated := written[key]; repeated {
			continue
		}
		written[key] = struct{}{}
		names = append(names, key)
	}
	for _, key := range slices.Sorted(maps.Keys(properties)) {
		if _, done := written[key]; !done {
			names = append(names, key)
		}
	}
	first := true
	out.WriteByte('{')
	for _, key := range names {
		if err := writeMemberName(out, &first, key); err != nil {
			return err
		}
		if err := writeSubschema(out, properties[key]); err != nil {
			return err
		}
	}
	out.WriteByte('}')
	return nil
}

func writeSchemaList(out *bytes.Buffer, schemas []any) error {
	out.WriteByte('[')
	for i, schema := range schemas {
		if i > 0 {
			out.WriteByte(',')
		}
		if err := writeSubschema(out, schema); err != nil {
			return err
		}
	}
	out.WriteByte(']')
	return nil
}

func writeSubschema(out *bytes.Buffer, value any) error {
	if schema, ok := value.(map[string]any); ok {
		return writeOrderedSchema(out, schema)
	}
	return writeJSON(out, value)
}

func writeJSON(out *bytes.Buffer, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	out.Write(encoded)
	return nil
}

func writeMemberName(out *bytes.Buffer, first *bool, key string) error {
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
	return nil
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
