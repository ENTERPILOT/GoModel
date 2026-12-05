package jsonargs

import (
	"encoding/json"
	"testing"
)

// A number too large for float64 is still valid JSON: it neither hides
// the string values nor counts as a repeated key.
func TestLargeNumberIsStillJSON(t *testing.T) {
	raw := json.RawMessage(`{"n":1e400,"q":"a"}`)
	v, values, ok := Strings(raw)
	if !ok || v == nil {
		t.Fatalf("1e400 made the arguments non-JSON: ok=%v", ok)
	}
	if len(values) != 1 || values[0] != "a" {
		t.Fatalf("values = %v", values)
	}
	if RepeatsKey(raw) {
		t.Fatal("counted as a repeated key")
	}
	if !RepeatsKey(json.RawMessage(`{"q":"a","q":"b"}`)) {
		t.Fatal("a repeated key was not seen")
	}
	if _, values, ok := Strings(json.RawMessage(`{"q":"a","q":"b"}`)); ok || values != nil {
		t.Fatal("a repeated key yielded values")
	}
}
