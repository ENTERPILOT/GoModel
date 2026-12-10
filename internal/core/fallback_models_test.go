package core

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnknownJSONFields_FallbackModels(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []string
	}{
		{name: "no member", body: `{"model":"a","messages":[]}`},
		{name: "null", body: `{"model":"a","models":null,"messages":[]}`},
		{name: "empty array", body: `{"model":"a","models":[],"messages":[]}`},
		{name: "array of names", body: `{"model":"a","models":["b","c"],"messages":[]}`, want: []string{"b", "c"}},
		{name: "escaped name", body: `{"model":"a","models":["vend\u006fr\/b"],"messages":[]}`, want: []string{"vendor/b"}},
		{name: "bare string", body: `{"model":"a","models":"b","messages":[]}`, want: []string{"b"}},
		{name: "nested array", body: `{"model":"a","models":[["b"],"c"],"messages":[]}`, want: []string{"b", "c"}},
		{name: "object entry", body: `{"model":"a","models":[{"id":"b"}],"messages":[]}`, want: []string{"b"}},
		{name: "object", body: `{"model":"a","models":{"first":"b","rest":["c"]},"messages":[]}`, want: []string{"b", "c"}},
		{name: "escaped member name", body: `{"model":"a","m\u006fdels":["b"],"messages":[]}`, want: []string{"b"}},
		{name: "member of a nested object", body: `{"model":"a","metadata":{"models":["b"]},"messages":[]}`},
		{name: "entries that name no model", body: `{"model":"a","models":[1,true,null],"messages":[]}`},
		{name: "repeated member", body: `{"models":["b"],"model":"a","models":["c"],"messages":[]}`, want: []string{"b", "c"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req ChatRequest
			require.NoError(t, json.Unmarshal([]byte(tt.body), &req))

			assert.Equal(t, tt.want, req.ExtraFields.FallbackModels())
			assert.Equal(t, tt.want, FallbackModels([]byte(tt.body)))
		})
	}
}

func TestFallbackModels_IgnoresBodiesThatAreNotAnObject(t *testing.T) {
	for _, body := range []string{"", "null", `"models"`, `[{"models":["b"]}]`, "--boundary\r\nname=models"} {
		assert.Empty(t, FallbackModels([]byte(body)), body)
	}
}
