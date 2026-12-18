package apiaccess

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeLimit(t *testing.T) {
	tests := []struct {
		name    string
		entries []string
		want    []string
		wantErr string
	}{
		{name: "no list sets no limit"},
		{name: "an empty list sets no limit", entries: []string{}},
		{name: "blank entries set no limit", entries: []string{" ", ""}},
		{name: "entries are canonical", entries: []string{" Gemini ", "post /v1/embeddings", "OPENAI"}, want: []string{"openai", "gemini", "POST /v1/embeddings"}},
		{name: "standard and passthrough", entries: []string{"passthrough", "info", "standard"}, want: []string{"standard", "passthrough"}},
		{name: "a passthrough pattern", entries: []string{"/p/openrouter/*"}, want: []string{"/p/openrouter/*"}},

		{name: "the admin group", entries: []string{"standard", "Admin"}, wantErr: `cannot limit the "admin" group`},
		{name: "an admin route", entries: []string{"/admin/users"}, wantErr: `"admin" group`},
		{name: "an unknown group", entries: []string{"embeddings"}, wantErr: "unknown API access group"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeLimit(tt.entries)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestWithinLimit(t *testing.T) {
	limit := []string{"openai", "POST /p/openrouter/v1/chat/completions"}
	tests := []struct {
		name   string
		limit  []string
		group  Group
		method string
		path   string
		want   bool
	}{
		{name: "no limit lets a model route through", group: Gemini, method: http.MethodGet, path: "/v1beta/models", want: true},
		{name: "no limit lets passthrough through", group: Passthrough, method: http.MethodGet, path: "/p/openai/v1/models", want: true},
		{name: "a named group", limit: limit, group: OpenAI, method: http.MethodPost, path: "/v1/chat/completions", want: true},
		{name: "the info routes a named group opens", limit: limit, group: Info, method: http.MethodGet, path: "/v1/models", want: true},
		{name: "another group", limit: limit, group: Gemini, method: http.MethodGet, path: "/v1beta/models"},
		{name: "a pattern", limit: limit, group: Passthrough, method: http.MethodPost, path: "/p/openrouter/v1/chat/completions", want: true},
		{name: "the rest of a pattern's group", limit: limit, group: Passthrough, method: http.MethodGet, path: "/p/openrouter/v1/models"},
		{name: "the admin API is never limited", limit: limit, group: Admin, method: http.MethodGet, path: "/admin/users", want: true},
		{name: "a list without a readable entry refuses", limit: []string{"embeddings"}, group: OpenAI, method: http.MethodPost, path: "/v1/embeddings"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, WithinLimit(tt.limit, tt.group, tt.method, tt.path))
		})
	}
}
