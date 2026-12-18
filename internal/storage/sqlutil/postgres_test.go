package sqlutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPostgresJSON(t *testing.T) {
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
			assert.Equal(t, tt.want, PostgresJSON(tt.in))
		})
	}
}

func TestPostgresText(t *testing.T) {
	values := []any{"ok", "a\x00b", "bad\xff", 7, nil}
	PostgresText(values)
	assert.Equal(t, []any{"ok", "ab", "bad�", 7, nil}, values)
}

func TestPostgresStrings(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil stays nil", nil, nil},
		{"clean set is left alone", []string{"a", "b", "a"}, []string{"a", "b", "a"}},
		{"NUL is dropped", []string{"a\x00b", "c"}, []string{"ab", "c"}},
		{"invalid UTF-8 is replaced", []string{"bad\xff"}, []string{"bad\uFFFD"}},
		{"cleaned duplicate is stored once", []string{"ab", "a\x00b", "c"}, []string{"ab", "c"}},
		{"two cleaned values that match are stored once", []string{"a\x00b", "ab\x00"}, []string{"ab"}},
		{"value that cleans to nothing is dropped", []string{"\x00", "a"}, []string{"a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PostgresStrings(tt.in))
		})
	}
}
