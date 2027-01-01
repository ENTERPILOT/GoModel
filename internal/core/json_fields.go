package core

import (
	"bytes"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/goccy/go-json"

	"github.com/tidwall/gjson"
)

// jsonFieldNames returns the JSON member names of v's exported struct fields,
// honoring `json` tags and skipping "-". Known-field lists are derived from
// the struct definitions once at package init so they cannot drift: a
// hand-maintained list that misses a newly added typed field would preserve
// that field as an unknown extra too, double-emitting it on marshal.
func jsonFieldNames(v any) []string {
	t := reflect.TypeOf(v)
	names := make([]string, 0, t.NumField())
	for field := range t.Fields() {
		if !field.IsExported() {
			continue
		}
		if field.Anonymous {
			names = append(names, jsonFieldNames(reflect.New(field.Type).Elem().Interface())...)
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		names = append(names, name)
	}
	return names
}

// UnknownJSONFields stores unknown JSON object members as a single raw object.
// This avoids allocating a map for every decoded chat-family request while
// still allowing lookups and round-trip preservation when needed.
type UnknownJSONFields struct {
	raw json.RawMessage
}

// CloneRawJSON returns a detached copy of a raw JSON value.
// IsJSONNull reports whether trimmed JSON data is empty or the null literal.
func IsJSONNull(trimmed []byte) bool {
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func CloneRawJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// CloneOptionalJSONObject validates and clones an optional raw JSON object.
// Empty and null values are treated as absent.
func CloneOptionalJSONObject(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if IsJSONNull(trimmed) {
		return nil, nil
	}
	if trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, fmt.Errorf("JSON value must be an object")
	}
	return CloneRawJSON(trimmed), nil
}

// CloneUnknownJSONFields returns a detached copy of a raw unknown-field object.
func CloneUnknownJSONFields(fields UnknownJSONFields) UnknownJSONFields {
	return UnknownJSONFields{raw: CloneRawJSON(fields.raw)}
}

// UnknownJSONFieldsFromMap converts a raw field map into a compact JSON object.
func UnknownJSONFieldsFromMap(fields map[string]json.RawMessage) UnknownJSONFields {
	return unknownJSONFieldsFromMap(fields, true)
}

func unknownJSONFieldsFromMap(fields map[string]json.RawMessage, cloneValues bool) UnknownJSONFields {
	if len(fields) == 0 {
		return UnknownJSONFields{}
	}

	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	buf := bytes.NewBuffer(make([]byte, 0, len(keys)*16))
	buf.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		keyBody, err := json.Marshal(key)
		if err != nil {
			panic(fmt.Sprintf("core: marshal unknown JSON field key %q: %v", key, err))
		}
		buf.Write(keyBody)
		buf.WriteByte(':')
		rawValue := fields[key]
		if cloneValues {
			rawValue = CloneRawJSON(rawValue)
		}
		if len(rawValue) == 0 {
			buf.WriteString("null")
			continue
		}
		buf.Write(rawValue)
	}
	buf.WriteByte('}')
	return UnknownJSONFields{raw: buf.Bytes()}
}

// MergeUnknownJSONFields returns base with the given raw members added; additions
// override existing members on key conflict. It lets translation layers inject
// derived fields (such as a chat response_format mapped from a Responses text
// format) into a request's passthrough object without a dedicated typed field.
func MergeUnknownJSONFields(base UnknownJSONFields, additions map[string]json.RawMessage) (UnknownJSONFields, error) {
	if len(additions) == 0 {
		return base, nil
	}
	additionFields := UnknownJSONFieldsFromMap(additions)
	if err := validateUnknownJSONObject(additionFields.raw); err != nil {
		return UnknownJSONFields{}, err
	}
	if base.IsEmpty() {
		return additionFields, nil
	}

	overrideKeys := make(map[string]struct{}, len(additions))
	for key := range additions {
		overrideKeys[key] = struct{}{}
	}

	merged, err := mergeUnknownJSONFieldsRaw(base.raw, additionFields.raw, overrideKeys)
	if err != nil {
		return UnknownJSONFields{}, err
	}
	return UnknownJSONFields{raw: merged}, nil
}

func mergeUnknownJSONFieldsRaw(baseBody, additionBody []byte, overrideKeys map[string]struct{}) ([]byte, error) {
	baseBody = bytes.TrimSpace(baseBody)
	additionBody = bytes.TrimSpace(additionBody)
	if len(additionBody) == 0 || bytes.Equal(additionBody, []byte("{}")) {
		return CloneRawJSON(baseBody), nil
	}
	if len(baseBody) == 0 || bytes.Equal(baseBody, []byte("{}")) {
		return CloneRawJSON(additionBody), nil
	}

	totalCap, err := mergedJSONObjectCap(len(baseBody), len(additionBody))
	if err != nil {
		return nil, err
	}

	buf := bytes.NewBuffer(make([]byte, 0, totalCap))
	buf.WriteByte('{')
	wrote := false
	if err := appendUnknownJSONMembers(buf, baseBody, overrideKeys, &wrote); err != nil {
		return nil, err
	}
	if err := appendUnknownJSONMembers(buf, additionBody, nil, &wrote); err != nil {
		return nil, err
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func validateUnknownJSONObject(body []byte) error {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || bytes.Equal(body, []byte("{}")) {
		return nil
	}
	if !gjson.ValidBytes(body) {
		return fmt.Errorf("invalid JSON object")
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return fmt.Errorf("expected JSON object")
	}
	return nil
}

func appendUnknownJSONMembers(buf *bytes.Buffer, body []byte, skip map[string]struct{}, wrote *bool) error {
	body = bytes.TrimSpace(body)
	if err := validateUnknownJSONObject(body); err != nil {
		return err
	}
	if len(body) == 0 || bytes.Equal(body, []byte("{}")) {
		return nil
	}
	root := gjson.ParseBytes(body)

	root.ForEach(func(key, value gjson.Result) bool {
		if _, shouldSkip := skip[key.String()]; shouldSkip {
			return true
		}
		if *wrote {
			buf.WriteByte(',')
		}
		buf.WriteString(key.Raw)
		buf.WriteByte(':')
		buf.WriteString(value.Raw)
		*wrote = true
		return true
	})
	return nil
}

// Lookup returns the raw JSON value for key or nil when absent. It scans the
// stored object on demand so single lookups stay allocation-light, but
// repeated lookups on the same value are linear in the raw JSON size; reach
// for HasAny when several keys are only tested for presence.
//
// Keys are matched literally. The scan deliberately does not use a gjson path,
// which would read "a.b" as a nested lookup and "x*" as a wildcard.
//
// A member whose value the request decoder would reject is reported as absent,
// so callers never receive bytes they cannot hand back to a JSON decoder. A
// container can only hold such a value if it was built from an invalid raw map.
func (fields UnknownJSONFields) Lookup(key string) json.RawMessage {
	var found json.RawMessage
	fields.forEachMember(func(name string, value gjson.Result) bool {
		if name != key || !decoderAcceptsJSONValue(value.Raw) {
			return true
		}
		found = CloneRawJSON(json.RawMessage(value.Raw))
		return false
	})
	return found
}

// LookupAll returns every raw value stored under key, in document order. A
// body may repeat a member, and most upstream decoders keep the last
// occurrence where Lookup reports the first, so a check that bounds a value
// must see them all.
func (fields UnknownJSONFields) LookupAll(key string) []json.RawMessage {
	var found []json.RawMessage
	fields.forEachMember(func(name string, value gjson.Result) bool {
		if name == key && decoderAcceptsJSONValue(value.Raw) {
			found = append(found, CloneRawJSON(json.RawMessage(value.Raw)))
		}
		return true
	})
	return found
}

// Respelled returns the names of the members that spell one of keys in
// another letter case. A decoder that matches member names
// case-insensitively, as Go's do, reads such a member as the key itself, so
// a check that bounds a key must not let its respellings through.
func (fields UnknownJSONFields) Respelled(keys ...string) []string {
	var names []string
	fields.forEachMember(func(name string, _ gjson.Result) bool {
		if !slices.Contains(keys, name) && slices.ContainsFunc(keys, func(key string) bool { return strings.EqualFold(key, name) }) {
			names = append(names, name)
		}
		return true
	})
	return names
}

// Rewritten returns the fields with every member replaced by what rewrite
// returns for it; see RewriteJSONObject. The fields are returned as they are
// when rewrite changes nothing.
func (fields UnknownJSONFields) Rewritten(rewrite func(name string, value json.RawMessage) json.RawMessage) UnknownJSONFields {
	raw, changed := RewriteJSONObject(fields.raw, rewrite)
	if !changed {
		return fields
	}
	return UnknownJSONFields{raw: raw}
}

// RewriteJSONObject returns object with every member replaced by what rewrite
// returns for it: the value to keep, or nil to drop the member. Members are
// visited in document order, a repeated one once per occurrence, so the
// rewrite reaches every occurrence whichever one a decoder keeps. changed is
// false, and object is returned as it is, when rewrite changes nothing or
// object is not a JSON object.
func RewriteJSONObject(object json.RawMessage, rewrite func(name string, value json.RawMessage) json.RawMessage) (rewritten json.RawMessage, changed bool) {
	root := gjson.ParseBytes(object)
	if !root.IsObject() {
		return object, false
	}
	buf := bytes.NewBuffer(make([]byte, 0, len(object)))
	buf.WriteByte('{')
	root.ForEach(func(key, value gjson.Result) bool {
		kept := rewrite(key.String(), json.RawMessage(value.Raw))
		if kept == nil {
			changed = true
			return true
		}
		changed = changed || string(kept) != value.Raw
		if buf.Len() > 1 {
			buf.WriteByte(',')
		}
		buf.WriteString(key.Raw)
		buf.WriteByte(':')
		buf.Write(kept)
		return true
	})
	if !changed {
		return object, false
	}
	buf.WriteByte('}')
	return buf.Bytes(), true
}

// HasAny reports whether any of the named members is present, in one pass over
// the stored object rather than one pass per key. Callers that only test for
// presence — the prompt-cache planner checks six directive keys on every
// message, content part and tool call — would otherwise rescan the same raw
// JSON once per key.
func (fields UnknownJSONFields) HasAny(keys ...string) bool {
	if len(keys) == 0 {
		return false
	}
	present := false
	fields.forEachMember(func(name string, value gjson.Result) bool {
		if !slices.Contains(keys, name) || !decoderAcceptsJSONValue(value.Raw) {
			return true
		}
		present = true
		return false
	})
	return present
}

// decoderAcceptsJSONValue reports whether raw is a value the request decoder
// accepts. A member the gateway accepted on the way in must not become
// invisible on the way out, so the decoder, not gjson, has the final say.
//
// gjson's verdict settles the common case without allocating; only a value it
// rejects is put to the decoder.
func decoderAcceptsJSONValue(raw string) bool {
	if gjson.Valid(raw) {
		return true
	}
	var value json.RawMessage
	return json.Unmarshal([]byte(raw), &value) == nil
}

// forEachMember visits the stored members in document order until visit
// returns false. A value that is not a JSON object has no members.
func (fields UnknownJSONFields) forEachMember(visit func(name string, value gjson.Result) bool) {
	if len(fields.raw) == 0 {
		return
	}
	root := gjson.ParseBytes(fields.raw)
	if !root.IsObject() {
		return
	}
	root.ForEach(func(key, value gjson.Result) bool {
		return visit(key.String(), value)
	})
}

// IsEmpty reports whether the container has no stored fields.
func (fields UnknownJSONFields) IsEmpty() bool {
	trimmed := bytes.TrimSpace(fields.raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}"))
}

// Without returns the fields without the named members. Other members,
// including duplicate unknown keys, retain their original JSON representation.
func (fields UnknownJSONFields) Without(keys ...string) UnknownJSONFields {
	if fields.IsEmpty() || len(keys) == 0 {
		return fields
	}
	skip := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		skip[key] = struct{}{}
	}

	var buf bytes.Buffer
	buf.Grow(len(fields.raw))
	buf.WriteByte('{')
	wrote := false
	if err := appendUnknownJSONMembers(&buf, fields.raw, skip, &wrote); err != nil {
		// UnknownJSONFields can only be constructed from validated JSON. Retain the
		// original value if an impossible malformed internal value reaches here.
		return fields
	}
	buf.WriteByte('}')
	if !wrote {
		return UnknownJSONFields{}
	}
	return UnknownJSONFields{raw: buf.Bytes()}
}

// Only returns the fields restricted to the named members, for upstreams
// with a closed schema. It returns fields itself when nothing is dropped.
// Kept members retain their original JSON representation.
func (fields UnknownJSONFields) Only(keys ...string) UnknownJSONFields {
	var drop []string
	fields.forEachMember(func(name string, _ gjson.Result) bool {
		// Duplicates are fine: Without collapses them into a set.
		if !slices.Contains(keys, name) {
			drop = append(drop, name)
		}
		return true
	})
	if len(drop) == 0 {
		return fields
	}
	return fields.Without(drop...)
}

// WithoutCaseVariants returns the fields without the members named like one of
// keys in another letter case: equal under Unicode case folding, which is how
// a case-insensitive JSON decoder matches member names, but spelled
// differently. A member spelled exactly like a key is kept. It returns fields
// itself when nothing is dropped.
func (fields UnknownJSONFields) WithoutCaseVariants(keys ...string) UnknownJSONFields {
	if len(keys) == 0 {
		return fields
	}
	var drop []string
	fields.forEachMember(func(name string, _ gjson.Result) bool {
		if slices.Contains(keys, name) {
			return true
		}
		for _, key := range keys {
			if strings.EqualFold(name, key) {
				drop = append(drop, name)
				break
			}
		}
		return true
	})
	if len(drop) == 0 {
		return fields
	}
	return fields.Without(drop...)
}

// jsonFieldSet answers "is this key a known typed field?" in O(1). Use it via
// jsonFieldSetOf for the derived struct lists (dozens of fields, checked once
// per JSON key of every decoded request); the variadic
// extractUnknownJSONFields stays optimal for the hand-listed callers with a
// handful of fields, where a linear scan beats a map lookup.
type jsonFieldSet map[string]struct{}

// jsonFieldSetOf derives the known-field set from v's struct definition, like
// jsonFieldNames but as a lookup set.
func jsonFieldSetOf(v any) jsonFieldSet {
	names := jsonFieldNames(v)
	set := make(jsonFieldSet, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}

// extractUnknownJSONFields captures the object's keys that are not in
// knownFields, preserving their raw bytes for passthrough (Postel's Law).
//
// Precondition: data must already be valid JSON. Every caller is an
// UnmarshalJSON method that calls json.Unmarshal on the same bytes first, so a
// separate gjson.ValidBytes walk here would re-scan the whole document for no
// benefit. The cheap first-byte and IsObject checks remain to reject non-object
// JSON explicitly.
func extractUnknownJSONFields(data []byte, knownFields ...string) (UnknownJSONFields, error) {
	return extractUnknownJSONFieldsWith(data, func(key string) bool {
		return slices.Contains(knownFields, key)
	})
}

// extractUnknownJSONFieldsFold is extractUnknownJSONFields for a request whose
// known fields are checked before it is forwarded. A key that spells a known
// field in another letter case is one the decoder already read as that field,
// so it is dropped: forwarded beside the checked value, it could be the one a
// provider reads.
func extractUnknownJSONFieldsFold(data []byte, knownFields ...string) (UnknownJSONFields, error) {
	return extractUnknownJSONFieldsWith(data, func(key string) bool {
		return slices.ContainsFunc(knownFields, func(known string) bool { return strings.EqualFold(known, key) })
	})
}

// extractUnknownJSONFieldsSet is extractUnknownJSONFields with a precomputed
// known-field set, for the struct-derived lists too large to scan per key.
func extractUnknownJSONFieldsSet(data []byte, known jsonFieldSet) (UnknownJSONFields, error) {
	return extractUnknownJSONFieldsWith(data, func(key string) bool {
		_, ok := known[key]
		return ok
	})
}

func extractUnknownJSONFieldsWith(data []byte, isKnown func(string) bool) (UnknownJSONFields, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return UnknownJSONFields{}, fmt.Errorf("expected JSON object")
	}

	// Parsed in place: isKnown only compares the key, and every byte kept is
	// copied into buf below.
	root := parseJSONInPlace(data)
	if !root.IsObject() {
		return UnknownJSONFields{}, fmt.Errorf("expected JSON object")
	}

	// The buffer is sized on the first unknown member so objects without
	// extras (the common case) allocate nothing here. It is pre-sized for
	// typical unknown-field payloads without reserving request-sized
	// capacity: the result is retained on the decoded request for its whole
	// lifetime, so a body-sized backing array would pin a full body copy per
	// decoded object even when the extras are a few bytes.
	var buf bytes.Buffer
	wrote := false
	root.ForEach(func(key, value gjson.Result) bool {
		if isKnown(key.String()) {
			return true
		}
		if wrote {
			buf.WriteByte(',')
		} else {
			buf.Grow(min(len(data), 256))
			buf.WriteByte('{')
		}
		buf.WriteString(key.Raw)
		buf.WriteByte(':')
		buf.WriteString(value.Raw)
		wrote = true
		return true
	})
	if !wrote {
		return UnknownJSONFields{}, nil
	}

	buf.WriteByte('}')
	raw := buf.Bytes()
	// Re-copy only when the buffer over-grew, so the retained extras never
	// pin significantly more capacity than their own length.
	if cap(raw)-len(raw) > 1024 {
		raw = bytes.Clone(raw)
	}
	return UnknownJSONFields{raw: raw}, nil
}

func marshalWithUnknownJSONFields(base any, extraFields UnknownJSONFields) ([]byte, error) {
	if extraFields.IsEmpty() {
		return json.Marshal(base)
	}
	return marshalMergingUnknownJSONObject(base, extraFields.raw)
}

func mergeUnknownJSONObject(baseBody, extraBody []byte) ([]byte, error) {
	baseBody = bytes.TrimSpace(baseBody)
	extraBody = bytes.TrimSpace(extraBody)
	if len(extraBody) == 0 || bytes.Equal(extraBody, []byte("{}")) {
		return CloneRawJSON(baseBody), nil
	}
	if len(baseBody) == 0 {
		return nil, fmt.Errorf("base JSON object is empty")
	}
	if baseBody[0] != '{' || baseBody[len(baseBody)-1] != '}' {
		return nil, fmt.Errorf("base JSON is not an object")
	}
	if extraBody[0] != '{' || extraBody[len(extraBody)-1] != '}' {
		return nil, fmt.Errorf("unknown JSON fields are not an object")
	}
	if bytes.Equal(baseBody, []byte("{}")) {
		return CloneRawJSON(extraBody), nil
	}

	totalCap, err := mergedJSONObjectCap(len(baseBody), len(extraBody))
	if err != nil {
		return nil, err
	}
	merged := make([]byte, 0, totalCap)
	merged = append(merged, baseBody[:len(baseBody)-1]...)
	if !bytes.Equal(extraBody, []byte("{}")) {
		merged = append(merged, ',')
		merged = append(merged, extraBody[1:]...)
	}
	return merged, nil
}

func mergedJSONObjectCap(baseLen, extraLen int) (int, error) {
	if extraLen <= 0 {
		return 0, fmt.Errorf("unknown JSON fields are empty")
	}
	if baseLen > math.MaxInt-(extraLen-1) {
		return 0, fmt.Errorf("combined JSON object too large")
	}
	return baseLen + extraLen - 1, nil
}
