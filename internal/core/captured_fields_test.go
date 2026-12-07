package core

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Stored captured fields are read back through this type, so a number has to
// survive the decode as the client wrote it.
func TestCapturedFields_UnmarshalKeepsNumbers(t *testing.T) {
	const stored = `{"captured_fields":{"app":{"id":1234567890123456789,"price":0.10},"trace":"t-1"}}`
	var row struct {
		CapturedFields CapturedFields `json:"captured_fields"`
	}
	require.NoError(t, json.Unmarshal([]byte(stored), &row))

	assert.Equal(t, CapturedFields{
		"app":   map[string]any{"id": json.Number("1234567890123456789"), "price": json.Number("0.10")},
		"trace": "t-1",
	}, row.CapturedFields)

	encoded, err := json.Marshal(row)
	require.NoError(t, err)
	assert.Equal(t, stored, string(encoded))
}
