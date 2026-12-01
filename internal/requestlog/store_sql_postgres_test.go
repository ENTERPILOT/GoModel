package requestlog

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStorableJSON(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"no escape", `{"a":"b"}`, `{"a":"b"}`},
		{"nul escape", `{"a":"x\u0000y"}`, `{"a":"xy"}`},
		{"several", `["\u0000","\u0000\u0000"]`, `["",""]`},
		{"escaped backslash before u0000 text", `{"a":"\\u0000"}`, `{"a":"\\u0000"}`},
		{"escaped backslash then nul", `{"a":"\\\u0000"}`, `{"a":"\\"}`},
		{"other escapes kept", `{"a":"\n\u0001\"\u0000"}`, `{"a":"\n\u0001\""}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, storableJSON(tt.in))
		})
	}
}

func TestStorableForPostgres(t *testing.T) {
	values := []any{"ok", "a\x00b", "bad\xff", 7, nil}
	storableForPostgres(values)
	assert.Equal(t, []any{"ok", "ab", "bad�", 7, nil}, values)
}
