package sqlutil

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// PostgreSQL rejects a NUL byte or invalid UTF-8 in a text column, and the
// \u0000 escape in a JSON value. An authenticated request can carry either,
// and one such row fails the whole multi-row insert, so values bound for
// PostgreSQL are made storable first. SQLite stores them as they are.

// StorableText reports whether PostgreSQL accepts value in a text column.
func StorableText(value string) bool {
	return strings.IndexByte(value, 0) < 0 && utf8.ValidString(value)
}

// CleanText returns value as PostgreSQL can store it: NUL bytes are dropped
// and invalid UTF-8 is replaced.
func CleanText(value string) string {
	if StorableText(value) {
		return value
	}
	return strings.ReplaceAll(strings.ToValidUTF8(value, "\uFFFD"), "\x00", "")
}

// PostgresText cleans every string in a row's bind values in place.
func PostgresText(values []any) {
	for i, v := range values {
		if s, ok := v.(string); ok && !StorableText(s) {
			values[i] = CleanText(s)
		}
	}
}

// PostgresStrings cleans each string of a set stored as a JSON array, and
// drops the ones that cleaning leaves empty or equal to an earlier one: two
// values that differ only in what PostgreSQL cannot store would otherwise be
// stored, and counted, as the same value twice. A set that is already clean
// is returned as it is.
func PostgresStrings(values []string) []string {
	if !slices.ContainsFunc(values, func(v string) bool { return !StorableText(v) }) {
		return values
	}
	cleaned := make([]string, 0, len(values))
	for _, v := range values {
		if v = CleanText(v); v != "" && !slices.Contains(cleaned, v) {
			cleaned = append(cleaned, v)
		}
	}
	return cleaned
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
