package core

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
)

func TestChatReasoningText(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]json.RawMessage
		want   string
	}{
		{name: "no members", fields: nil, want: ""},
		{name: "reasoning_content", fields: map[string]json.RawMessage{"reasoning_content": json.RawMessage(`"a"`)}, want: "a"},
		{name: "vendor reasoning", fields: map[string]json.RawMessage{"reasoning": json.RawMessage(`"b"`)}, want: "b"},
		{name: "reasoning_content wins", fields: map[string]json.RawMessage{
			"reasoning_content": json.RawMessage(`"a"`),
			"reasoning":         json.RawMessage(`"b"`),
		}, want: "a"},
		{name: "empty reasoning_content falls through", fields: map[string]json.RawMessage{
			"reasoning_content": json.RawMessage(`""`),
			"reasoning":         json.RawMessage(`"b"`),
		}, want: "b"},
		{name: "non-string reasoning_content falls through", fields: map[string]json.RawMessage{
			"reasoning_content": json.RawMessage(`null`),
			"reasoning":         json.RawMessage(`"b"`),
		}, want: "b"},
		{name: "non-string members", fields: map[string]json.RawMessage{"reasoning": json.RawMessage(`{"effort":"low"}`)}, want: ""},
		{name: "text is not trimmed", fields: map[string]json.RawMessage{"reasoning_content": json.RawMessage(`" a "`)}, want: " a "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ChatReasoningText(UnknownJSONFieldsFromMap(tt.fields)))
		})
	}
}
