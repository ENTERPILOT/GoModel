package sqlutil

import (
	"strings"
	"unicode/utf8"
)

// PostgreSQL rejects a NUL byte or invalid UTF-8 in a text column, and the
// \u0000 escape in a JSON value. An authenticated request can carry either,
// and one such row fails the whole multi-row insert, so values bound for
// PostgreSQL are made storable first. SQLite stores them as they are.

// PostgresText cleans every string in a row's bind values in place: NUL bytes
// are dropped and invalid UTF-8 is replaced.
func PostgresText(values []any) {
	for i, v := range values {
		if s, ok := v.(string); ok && (strings.IndexByte(s, 0) >= 0 || !utf8.ValidString(s)) {
			values[i] = strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", "")
		}
	}
}

// PostgresJSON drops each \u0000 escape from a JSON document. A backslash
// in JSON always starts a two-byte escape or \uXXXX, so stepping over escape
// pairs keeps an escaped backslash followed by the text "u0000" intact.
func PostgresJSON(doc string) string {
	if !strings.Contains(doc, `\u0000`) {
		return doc
	}
	var b strings.Builder
	b.Grow(len(doc))
	for i := 0; i < len(doc); i++ {
		if doc[i] != '\\' || i+1 == len(doc) {
			b.WriteByte(doc[i])
			continue
		}
		if strings.HasPrefix(doc[i:], `\u0000`) {
			i += len(`\u0000`) - 1
			continue
		}
		b.WriteString(doc[i : i+2])
		i++
	}
	return b.String()
}
