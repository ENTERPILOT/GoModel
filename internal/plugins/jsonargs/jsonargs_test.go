package jsonargs

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A number too large for float64 is still valid JSON: it neither hides
// the string values nor counts as a repeated key. A repeated key yields
// nothing; malformed arguments are not "repeated" however they start.
func TestLargeNumberIsStillJSON(t *testing.T) {
	raw := json.RawMessage(`{"n":1e400,"q":"a"}`)
	v, values, ok := Strings(raw)
	require.True(t, ok, "1e400 made the arguments non-JSON")
	require.NotNil(t, v)
	require.Equal(t, []string{"a"}, values)
	assert.False(t, RepeatsKey(raw), "counted as a repeated key")

	dup := json.RawMessage(`{"q":"a","q":"b"}`)
	assert.True(t, RepeatsKey(dup), "a repeated key was not seen")
	_, values, ok = Strings(dup)
	assert.False(t, ok)
	assert.Nil(t, values)

	assert.False(t, RepeatsKey(json.RawMessage(`{"q":"a","q":"b","n":1e`)), "malformed: not a repeated-key error")
}
