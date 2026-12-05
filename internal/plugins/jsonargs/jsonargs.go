// Package jsonargs reads and rewrites the string values of tool-call
// arguments, so a plugin can treat each value as a text of its own without
// touching the JSON around it.
package jsonargs

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
)

// Strings decodes tool-call arguments and returns their string values in
// document order (object keys sorted), so each can be handled on its own
// and put back with [WithStrings]. Arguments that are not a JSON object or
// array yield nothing, and so does an object that repeats a key: a map
// would keep only the last value and hide the earlier one.
func Strings(args json.RawMessage) (any, []string, bool) {
	if dup, err := repeatsKey(args); dup || err != nil {
		return nil, nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber() // large integers survive the round trip
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, false
	}
	switch v.(type) {
	case map[string]any, []any:
		return v, collectStrings(v, nil), true
	}
	return nil, nil, false
}

func collectStrings(v any, out []string) []string {
	switch t := v.(type) {
	case string:
		return append(out, t)
	case []any:
		for _, item := range t {
			out = collectStrings(item, out)
		}
	case map[string]any:
		for _, key := range sortedKeys(t) {
			out = collectStrings(t[key], out)
		}
	}
	return out
}

// WithStrings returns the arguments with the string values replaced, in the
// order [Strings] listed them.
func WithStrings(v any, values []string) (json.RawMessage, error) {
	i := 0
	next := func() string {
		s := values[i]
		i++
		return s
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(replaceStrings(v, next)); err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(buf.Bytes())), nil
}

func replaceStrings(v any, next func() string) any {
	switch t := v.(type) {
	case string:
		return next()
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = replaceStrings(item, next)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for _, key := range sortedKeys(t) {
			out[key] = replaceStrings(t[key], next)
		}
		return out
	}
	return v
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Raw is the text of arguments that are not a JSON object or array: the
// decoded string when they are a JSON string (how a host keeps arguments
// that are not JSON), the bytes as they are otherwise.
func Raw(args json.RawMessage) string {
	var s string
	if json.Unmarshal(args, &s) == nil {
		return s
	}
	return string(args)
}

// repeatsKey reports whether any object in the JSON names a key twice.
// RepeatsKey reports whether any object in the arguments names a key
// twice: [Strings] yields nothing for such arguments, since a map would
// keep only the last value.
func RepeatsKey(raw []byte) bool {
	// Only valid arguments can be "repeated": malformed ones take the
	// not-JSON path, as before.
	return json.Valid(raw) && repeats(raw)
}

func repeats(raw []byte) bool {
	dup, _ := repeatsKey(raw)
	return dup
}

func repeatsKey(raw []byte) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // a number too large for float64 is still valid JSON
	t, err := dec.Token()
	if err != nil {
		return false, err
	}
	return repeatsIn(dec, t)
}

func repeatsIn(dec *json.Decoder, t json.Token) (bool, error) {
	d, ok := t.(json.Delim)
	if !ok {
		return false, nil
	}
	switch d {
	case '{':
		seen := map[string]bool{}
		for {
			k, err := dec.Token()
			if err != nil {
				return false, err
			}
			if d, ok := k.(json.Delim); ok && d == '}' {
				return false, nil
			}
			if seen[k.(string)] {
				return true, nil
			}
			seen[k.(string)] = true
			v, err := dec.Token()
			if err != nil {
				return false, err
			}
			if dup, err := repeatsIn(dec, v); dup || err != nil {
				return dup, err
			}
		}
	case '[':
		for {
			t, err := dec.Token()
			if err != nil {
				return false, err
			}
			if d, ok := t.(json.Delim); ok && d == ']' {
				return false, nil
			}
			if dup, err := repeatsIn(dec, t); dup || err != nil {
				return dup, err
			}
		}
	}
	return false, nil
}
