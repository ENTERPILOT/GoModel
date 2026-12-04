package authkeys

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeAllowedEndpoints(t *testing.T) {
	tests := []struct {
		name    string
		input   []string
		want    []string
		wantErr string
	}{
		{name: "empty list is unrestricted", input: nil, want: nil},
		{name: "blank entries are dropped", input: []string{"", "  "}, want: nil},
		{name: "path only", input: []string{" /v1/chat/completions "}, want: []string{"/v1/chat/completions"}},
		{name: "method is upper-cased", input: []string{"post   /v1/responses"}, want: []string{"POST /v1/responses"}},
		{name: "prefix wildcard", input: []string{"/p/openrouter/*"}, want: []string{"/p/openrouter/*"}},
		{name: "duplicates collapse in order", input: []string{"/v1/responses", "POST /v1/responses", "/v1/responses"}, want: []string{"/v1/responses", "POST /v1/responses"}},
		{name: "path is stored escaped", input: []string{"/v1/files/été"}, want: []string{"/v1/files/%C3%A9t%C3%A9"}},
		{name: "escaped path is kept", input: []string{"/v1/files/a%20b"}, want: []string{"/v1/files/a%20b"}},
		{name: "unknown method", input: []string{"FETCH /v1/responses"}, wantErr: "unknown method FETCH"},
		{name: "relative path", input: []string{"v1/responses"}, wantErr: "must start with a single /"},
		{name: "leading double slash", input: []string{"//evil/*"}, wantErr: "must start with a single /"},
		{name: "too many parts", input: []string{"POST /v1/responses now"}, wantErr: `use "/path" or "METHOD /path"`},
		{name: "query string", input: []string{"/v1/files?purpose=batch"}, wantErr: "query or fragment"},
		{name: "dot segment", input: []string{"/p/openrouter/../openai/*"}, wantErr: ". or .. segments"},
		{name: "wildcard inside the path", input: []string{"/p/*/chat/completions"}, wantErr: "wildcard"},
		{name: "wildcard suffix on a segment", input: []string{"/v1/resp*"}, wantErr: "wildcard"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeAllowedEndpoints(tt.input)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.True(t, IsValidationError(err))
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestEndpointAllowed(t *testing.T) {
	seat := []string{"POST /p/openrouter/v1/chat/completions"}
	tests := []struct {
		name    string
		allowed []string
		method  string
		path    string
		want    bool
	}{
		{name: "empty list allows everything", method: http.MethodDelete, path: "/v1/files/file_1", want: true},
		{name: "exact method and path", allowed: seat, method: http.MethodPost, path: "/p/openrouter/v1/chat/completions", want: true},
		{name: "other method", allowed: seat, method: http.MethodGet, path: "/p/openrouter/v1/chat/completions"},
		{name: "other passthrough endpoint", allowed: seat, method: http.MethodPost, path: "/p/openrouter/v1/embeddings"},
		{name: "path below an exact entry", allowed: seat, method: http.MethodPost, path: "/p/openrouter/v1/chat/completions/x"},
		{name: "passthrough path without the v1 alias", allowed: seat, method: http.MethodPost, path: "/p/openrouter/chat/completions"},
		{name: "translated route for the same model", allowed: seat, method: http.MethodPost, path: "/v1/chat/completions"},
		{name: "another provider", allowed: seat, method: http.MethodPost, path: "/p/openai/v1/chat/completions"},
		{name: "path without a method allows any method", allowed: []string{"/v1/responses"}, method: http.MethodGet, path: "/v1/responses", want: true},
		{name: "prefix allows paths under it", allowed: []string{"/v1/responses/*"}, method: http.MethodGet, path: "/v1/responses/resp_1/input_items", want: true},
		{name: "prefix does not allow its own root", allowed: []string{"/v1/responses/*"}, method: http.MethodPost, path: "/v1/responses"},
		{name: "prefix does not allow a sibling", allowed: []string{"/v1/responses/*"}, method: http.MethodPost, path: "/v1/responses_other"},
		{name: "dot segments cannot leave a prefix", allowed: []string{"/p/openrouter/*"}, method: http.MethodPost, path: "/p/openrouter/../openai/chat/completions"},
		{name: "encoded dot segments cannot leave a prefix", allowed: []string{"/p/openrouter/*"}, method: http.MethodPost, path: "/p/openrouter/%2e%2e/openai/chat/completions"},
		{name: "encoded slash is not the allowed path", allowed: []string{"/v1/chat/completions"}, method: http.MethodPost, path: "/v1/chat%2Fcompletions"},
		{name: "malformed escape", allowed: []string{"/v1/files/*"}, method: http.MethodGet, path: "/v1/files/%zz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, EndpointAllowed(tt.allowed, tt.method, tt.path))
		})
	}
}

func TestEndpointsCover(t *testing.T) {
	tests := []struct {
		name    string
		allowed []string
		entry   string
		want    bool
	}{
		{name: "unrestricted covers everything", entry: "/admin/*", want: true},
		{name: "same entry", allowed: []string{"POST /v1/responses"}, entry: "POST /v1/responses", want: true},
		{name: "any method covers one method", allowed: []string{"/v1/responses"}, entry: "POST /v1/responses", want: true},
		{name: "one method does not cover any method", allowed: []string{"POST /v1/responses"}, entry: "/v1/responses"},
		{name: "another method", allowed: []string{"POST /v1/responses"}, entry: "GET /v1/responses"},
		{name: "prefix covers a path under it", allowed: []string{"/p/openrouter/*"}, entry: "POST /p/openrouter/v1/chat/completions", want: true},
		{name: "prefix covers a narrower prefix", allowed: []string{"/p/*"}, entry: "/p/openrouter/*", want: true},
		{name: "narrower prefix does not cover a wider one", allowed: []string{"/p/openrouter/*"}, entry: "/p/*"},
		{name: "exact path does not cover a prefix", allowed: []string{"/v1/responses"}, entry: "/v1/responses/*"},
		{name: "exact path spelling the prefix does not cover it", allowed: []string{"POST /v1/responses/"}, entry: "POST /v1/responses/*"},
		{name: "same prefix", allowed: []string{"/v1/responses/*"}, entry: "POST /v1/responses/*", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, EndpointsCover(tt.allowed, tt.entry))
		})
	}
}
