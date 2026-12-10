package sqlxtest

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsTransientCatalogRace(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "tuple concurrently updated", err: &pgconn.PgError{Code: "XX000", Message: "tuple concurrently updated"}, want: true},
		{name: "deadlock", err: &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}, want: true},
		{name: "other internal error", err: &pgconn.PgError{Code: "XX000", Message: "something else broke"}, want: false},
		{name: "missing schema", err: &pgconn.PgError{Code: "3F000", Message: "schema does not exist"}, want: false},
		{name: "wrapped pg error", err: errors.Join(errors.New("exec"), &pgconn.PgError{Code: "XX000", Message: "tuple concurrently updated"}), want: true},
		{name: "non-pg error", err: errors.New("connection reset"), want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isTransientCatalogRace(tt.err)
			require.Equal(t, tt.want, got, "isTransientCatalogRace(%v) = %v, want %v", tt.err, got, tt.want)
		})
	}
}

func TestSanitizeIdentifier(t *testing.T) {
	assert.Equal(t, "teststore_sqlite", sanitizeIdentifier("TestStore/sqlite"))

	prefix := "TestUserStore/updates_the_allowed_models_of_"
	a := sanitizeIdentifier(prefix + "a_key")
	b := sanitizeIdentifier(prefix + "a_user")
	assert.NotEqual(t, a, b, "long names sharing a prefix must not share a database")
	assert.Len(t, a, maxIdentifierLen)
	assert.Equal(t, a, sanitizeIdentifier(prefix+"a_key"), "the same test must get the same name")
}
