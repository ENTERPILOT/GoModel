package users

import (
	"strings"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testCatalog []string

func (c testCatalog) ProviderNames() []string { return []string(c) }

func TestNormalizeAllowedModels(t *testing.T) {
	t.Parallel()
	catalog := testCatalog{"openai", "anthropic"}

	tests := []struct {
		name    string
		raw     []string
		want    []string
		wantErr bool
	}{
		{name: "empty", raw: nil, want: nil},
		{name: "blank entries dropped", raw: []string{" ", ""}, want: nil},
		{name: "exact", raw: []string{" openai/gpt-4o "}, want: []string{"openai/gpt-4o"}},
		{name: "provider wildcard", raw: []string{"anthropic/*"}, want: []string{"anthropic/"}},
		{name: "provider trailing slash", raw: []string{"anthropic/"}, want: []string{"anthropic/"}},
		{name: "global star", raw: []string{"*"}, want: []string{"/"}},
		{name: "model wide", raw: []string{"gpt-4o"}, want: []string{"gpt-4o"}},
		{name: "duplicates collapse", raw: []string{"anthropic/*", "anthropic/", "gpt-4o", "gpt-4o"}, want: []string{"anthropic/", "gpt-4o"}},
		{name: "unknown provider", raw: []string{"nope/*"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeAllowedModels(catalog, tc.raw)
			if tc.wantErr {
				require.Error(t, err)
				require.True(t, IsValidationError(err))

				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got, "NormalizeAllowedModels(%v) = %v, want %v", tc.raw, got, tc.want)
		})
	}
}

// virtualCatalog is testCatalog that also knows the virtual models.
type virtualCatalog struct {
	testCatalog
	virtual map[string]bool
}

func (c virtualCatalog) IsVirtualModel(name string) bool { return c.virtual[name] }

func TestNormalizeAllowedModelsAcceptsSlashNamedVirtualModel(t *testing.T) {
	t.Parallel()
	catalog := virtualCatalog{testCatalog: testCatalog{"openai"}, virtual: map[string]bool{"team/cheap": true}}

	got, err := NormalizeAllowedModels(catalog, []string{"team/cheap", "openai/gpt-4o"})
	require.NoError(t, err)
	assert.Equal(t, []string{"team/cheap", "openai/gpt-4o"}, got)

	_, err = NormalizeAllowedModels(catalog, []string{"team/missing"})
	require.Error(t, err)
	assert.True(t, IsValidationError(err))
}

func TestAllows(t *testing.T) {
	t.Parallel()
	gpt := core.ModelSelector{Provider: "openai", Model: "gpt-4o"}

	tests := []struct {
		name         string
		allowed      []string
		virtualModel string
		want         bool
	}{
		{"empty list", nil, "", true},
		{"selector matches", []string{"openai/"}, "", true},
		{"selector matches, virtual model unlisted", []string{"openai/"}, "smart", true},
		{"virtual model named", []string{"anthropic/", "smart"}, "smart", true},
		{"slash-named virtual model", []string{"team/cheap"}, "team/cheap", true},
		{"another virtual model named", []string{"smart"}, "other", false},
		{"named but not requested through it", []string{"smart"}, "", false},
		{"a provider wildcard is not a name", []string{"smart/"}, "smart", false},
		{"blank entries never match a missing name", []string{" "}, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, Allows(tc.allowed, gpt, tc.virtualModel))
		})
	}
}

func TestMatches(t *testing.T) {
	t.Parallel()
	gpt := core.ModelSelector{Provider: "openai", Model: "gpt-4o"}
	claude := core.ModelSelector{Provider: "anthropic", Model: "claude-sonnet-4-6"}
	groqOSS := core.ModelSelector{Provider: "groq", Model: "openai/gpt-oss-120b"}

	tests := []struct {
		name     string
		allowed  []string
		selector core.ModelSelector
		want     bool
	}{
		{name: "empty allows all", allowed: nil, selector: gpt, want: true},
		{name: "global", allowed: []string{"/"}, selector: claude, want: true},
		{name: "exact match", allowed: []string{"openai/gpt-4o"}, selector: gpt, want: true},
		{name: "exact mismatch", allowed: []string{"openai/gpt-4o"}, selector: claude, want: false},
		{name: "provider wide match", allowed: []string{"anthropic/"}, selector: claude, want: true},
		{name: "provider wide mismatch", allowed: []string{"anthropic/"}, selector: gpt, want: false},
		{name: "model wide match", allowed: []string{"gpt-4o"}, selector: gpt, want: true},
		{name: "model wide mismatch", allowed: []string{"gpt-4o"}, selector: claude, want: false},
		{name: "slash model exact", allowed: []string{"groq/openai/gpt-oss-120b"}, selector: groqOSS, want: true},
		{name: "any of several", allowed: []string{"anthropic/", "openai/gpt-4o"}, selector: gpt, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Matches(tc.allowed, tc.selector)
			require.Equal(t, tc.want, got, "Matches(%v, %s) = %v, want %v", tc.allowed, tc.selector.QualifiedModel(), got, tc.want)
		})
	}
}

func TestCovers(t *testing.T) {
	tests := []struct {
		allowed []string
		entry   string
		want    bool
	}{
		{allowed: nil, entry: "/", want: true},
		{allowed: []string{"/"}, entry: "/", want: true},
		{allowed: []string{"/"}, entry: "openai/gpt-4o", want: true},
		{allowed: []string{"openai/"}, entry: "openai/gpt-4o", want: true},
		{allowed: []string{"openai/"}, entry: "openai/", want: true},
		{allowed: []string{"openai/"}, entry: "/", want: false},
		{allowed: []string{"openai/"}, entry: "anthropic/claude", want: false},
		{allowed: []string{"openai/"}, entry: "gpt-4o", want: false},
		{allowed: []string{"openai/gpt-4o"}, entry: "openai/gpt-4o", want: true},
		{allowed: []string{"openai/gpt-4o"}, entry: "openai/", want: false},
		{allowed: []string{"openai/gpt-4o"}, entry: "gpt-4o", want: false},
		{allowed: []string{"gpt-4o"}, entry: "gpt-4o", want: true},
		{allowed: []string{"gpt-4o"}, entry: "openai/gpt-4o", want: true},
		{allowed: []string{"gpt-4o"}, entry: "openai/gpt-4o-mini", want: false},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.allowed, ",")+" covers "+tt.entry, func(t *testing.T) {
			assert.Equal(t, tt.want, Covers(tt.allowed, tt.entry))
		})
	}
}
