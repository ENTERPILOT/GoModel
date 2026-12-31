package apiaccess

import (
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalize(t *testing.T) {
	tests := []struct {
		name    string
		entries []string
		want    []string
		wantErr string
	}{
		{name: "no list is standard", want: []string{"standard"}},
		{name: "empty list is standard", entries: []string{}, want: []string{"standard"}},
		{name: "blank entries are dropped", entries: []string{" ", ""}, want: []string{"standard"}},
		{name: "names are lowercased and ordered", entries: []string{"Admin", " gemini ", "OPENAI"}, want: []string{"openai", "gemini", "admin"}},
		{name: "duplicates collapse", entries: []string{"mcp", "mcp", "/v1/files", "/v1/files"}, want: []string{"mcp", "/v1/files"}},
		{name: "standard drops the groups it covers", entries: []string{"info", "openai", "standard", "passthrough", "admin"}, want: []string{"standard", "passthrough", "admin"}},
		{name: "info is dropped beside a group that opens it", entries: []string{"info", "anthropic", "/v1/files/*"}, want: []string{"anthropic", "/v1/files/*"}},
		{name: "patterns follow names in the order given", entries: []string{"/v1/files/*", "info", "POST /v1/embeddings"}, want: []string{"info", "/v1/files/*", "POST /v1/embeddings"}},
		{name: "a method is uppercased", entries: []string{"post  /p/openrouter/v1/chat/completions"}, want: []string{"POST /p/openrouter/v1/chat/completions"}},
		{name: "a wildcard segment and a trailing wildcard", entries: []string{"GET /v1/files/*/content", "/p/openai/*"}, want: []string{"GET /v1/files/*/content", "/p/openai/*"}},
		{name: "an escaped segment is kept as written", entries: []string{"/v1/models/ft%3Agpt-4o"}, want: []string{"/v1/models/ft%3Agpt-4o"}},
		{name: "a colon and a dot inside a segment", entries: []string{"POST /v1beta/models/gemini-2.5-pro:generateContent"}, want: []string{"POST /v1beta/models/gemini-2.5-pro:generateContent"}},

		{name: "unknown group", entries: []string{"embeddings"}, wantErr: `unknown API access group "embeddings"`},
		{name: "the extension group cannot be named", entries: []string{"extension"}, wantErr: "unknown API access group"},
		{name: "unknown method", entries: []string{"FETCH /v1/models"}, wantErr: "unknown method"},
		{name: "too many fields", entries: []string{"GET /v1/models now"}, wantErr: "expected"},
		{name: "method without a path", entries: []string{"GET v1/models"}, wantErr: "must start with /"},
		{name: "root", entries: []string{"/"}, wantErr: "empty segment"},
		{name: "leading double slash", entries: []string{"//v1/models"}, wantErr: "empty segment"},
		{name: "trailing slash", entries: []string{"/v1/models/"}, wantErr: "empty segment"},
		{name: "wildcard first segment", entries: []string{"/*"}, wantErr: "first path segment"},
		{name: "wildcard first segment with more below", entries: []string{"GET /*/models"}, wantErr: "first path segment"},
		{name: "wildcard inside a segment", entries: []string{"/v1/files/file-*"}, wantErr: "whole path segment"},
		{name: "dot segment", entries: []string{"/v1/../admin/users"}, wantErr: "dot segment"},
		{name: "encoded dot segment", entries: []string{"/v1/%2e%2e/admin"}, wantErr: "dot segment"},
		{name: "encoded slash", entries: []string{"/v1/files/a%2Fb"}, wantErr: "encoded slash"},
		{name: "invalid escape", entries: []string{"/v1/files/%zz"}, wantErr: "invalid escape"},
		{name: "query string", entries: []string{"/v1/files?purpose=batch"}, wantErr: "percent-encode"},
		{name: "space inside the path", entries: []string{"/v1/my%20file", "/v1/my file"}, wantErr: "unknown method"},
		{name: "admin route", entries: []string{"/admin/auth-keys"}, wantErr: `"admin" group`},
		{name: "admin route with a method", entries: []string{"GET /admin/*"}, wantErr: `"admin" group`},
		{name: "admin route spelled another way", entries: []string{"/%61dmin/users"}, wantErr: `"admin" group`},
		{name: "admin route in upper case", entries: []string{"/ADMIN/users"}, wantErr: `"admin" group`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Normalize(tt.entries)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)

			again, err := Normalize(got)
			require.NoError(t, err)
			assert.Equal(t, got, again, "a canonical list is its own canonical form")
		})
	}
}

func TestAllowsGroups(t *testing.T) {
	all := append(Groups(), Extension)
	tests := []struct {
		name   string
		access []string
		want   []Group
	}{
		{name: "no entries", access: nil},
		{name: "standard", access: []string{"standard"}, want: []Group{OpenAI, Anthropic, Gemini, MCP, Info, Extension}},
		{name: "one group opens info too", access: []string{"gemini"}, want: []Group{Gemini, Info}},
		{name: "info only", access: []string{"info"}, want: []Group{Info}},
		{name: "a pattern opens no group", access: []string{"POST /v1/embeddings"}},
		{name: "passthrough only", access: []string{"passthrough"}, want: []Group{Passthrough}},
		{name: "admin only", access: []string{"admin"}, want: []Group{Admin}},
		{name: "everything", access: []string{"standard", "passthrough", "admin"}, want: all},
		{name: "an unknown entry opens nothing", access: []string{"batch", "Standard", "extension", ""}},
		{name: "an unknown entry beside a known one", access: []string{"realtime", "mcp"}, want: []Group{MCP, Info}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, group := range all {
				got := Allows(tt.access, group, http.MethodPost, "/some/route")
				assert.Equal(t, slices.Contains(tt.want, group), got, "group %s", group)
			}
			assert.False(t, Allows(tt.access, "", http.MethodPost, "/some/route"), "a route without a group")
		})
	}
}

func TestAllowsPatterns(t *testing.T) {
	const chat = "/p/openrouter/v1/chat/completions"
	tests := []struct {
		name    string
		pattern string
		method  string
		path    string
		want    bool
	}{
		{name: "exact path, any method", pattern: chat, method: http.MethodGet, path: chat, want: true},
		{name: "exact path and method", pattern: "POST " + chat, method: http.MethodPost, path: chat, want: true},
		{name: "another method", pattern: "POST " + chat, method: http.MethodGet, path: chat},
		{name: "a method is matched as written", pattern: "POST " + chat, method: "post", path: chat},
		{name: "a longer path", pattern: chat, method: http.MethodPost, path: chat + "/extra"},
		{name: "a shorter path", pattern: chat, method: http.MethodPost, path: "/p/openrouter/v1/chat"},
		{name: "a prefix of a segment", pattern: chat, method: http.MethodPost, path: chat + "s"},
		{name: "another provider", pattern: chat, method: http.MethodPost, path: "/p/openai/v1/chat/completions"},
		{name: "case differs", pattern: chat, method: http.MethodPost, path: "/p/OpenRouter/v1/chat/completions"},

		{name: "wildcard segment", pattern: "/v1/files/*/content", method: http.MethodGet, path: "/v1/files/file-1/content", want: true},
		{name: "wildcard segment takes exactly one", pattern: "/v1/files/*/content", method: http.MethodGet, path: "/v1/files/a/b/content"},
		{name: "wildcard segment takes at least one", pattern: "/v1/files/*/content", method: http.MethodGet, path: "/v1/files/content"},
		{name: "wildcard provider", pattern: "POST /p/*/v1/chat/completions", method: http.MethodPost, path: chat, want: true},

		{name: "trailing wildcard, one below", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/models", want: true},
		{name: "trailing wildcard, many below", pattern: "/p/openrouter/*", method: http.MethodPost, path: chat, want: true},
		{name: "trailing wildcard needs something below", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter"},
		{name: "trailing wildcard and a trailing slash", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/"},
		{name: "trailing wildcard stays under its prefix", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter2/models"},

		{name: "escaped spelling of a literal", pattern: chat, method: http.MethodPost, path: "/p/openrouter/v1/chat/completion%73"},
		{name: "escaped segment matched as written", pattern: "/v1/models/ft%3Agpt-4o", method: http.MethodGet, path: "/v1/models/ft%3Agpt-4o", want: true},
		{name: "escaped segment in another case", pattern: "/v1/models/ft%3Agpt-4o", method: http.MethodGet, path: "/v1/models/ft%3agpt-4o"},
		{name: "escaped characters under a wildcard", pattern: "/v1/files/*", method: http.MethodGet, path: "/v1/files/a%20b%3Ac", want: true},

		{name: "dot-dot segment", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/../admin/users"},
		{name: "dot segment", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/./models"},
		{name: "encoded dot-dot segment", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/%2e%2e/admin"},
		{name: "encoded dot-dot in upper case", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/%2E%2E/admin"},
		{name: "half-encoded dot-dot", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/.%2e/admin"},
		{name: "dot-dot before the matched part", pattern: chat, method: http.MethodPost, path: "/v1/.." + chat},
		{name: "dot-dot under a wildcard segment", pattern: "/p/*/v1/chat/completions", method: http.MethodPost, path: "/p/../v1/chat/completions"},
		{name: "leading double slash", pattern: chat, method: http.MethodPost, path: "/" + chat},
		{name: "empty segment in the middle", pattern: "/p/*/v1/chat/completions", method: http.MethodPost, path: "/p//v1/chat/completions"},
		{name: "empty segment under a trailing wildcard", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/a//b"},
		{name: "trailing slash", pattern: chat, method: http.MethodPost, path: chat + "/"},
		{name: "encoded slash under a wildcard segment", pattern: "/p/*/v1/chat/completions", method: http.MethodPost, path: "/p/a%2Fb/v1/chat/completions"},
		{name: "encoded slash under a trailing wildcard", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/a%2f..%2fb"},
		{name: "invalid escape", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/%zz"},
		{name: "truncated escape", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/a%2"},
		{name: "dotted name is not a dot segment", pattern: "/p/openrouter/*", method: http.MethodGet, path: "/p/openrouter/files/a..b", want: true},
		{name: "path without a leading slash", pattern: chat, method: http.MethodPost, path: chat[1:]},
		{name: "empty path", pattern: chat, method: http.MethodPost, path: ""},

		// Patterns no write accepts, as another version might have stored them.
		{name: "stored wildcard-first pattern", pattern: "/*", method: http.MethodGet, path: "/v1/models"},
		{name: "stored wildcard-first pattern with more", pattern: "/*/models", method: http.MethodGet, path: "/v1/models"},
		{name: "stored lower-case method", pattern: "post " + chat, method: http.MethodPost, path: chat},
		{name: "stored pattern without a leading slash", pattern: chat[1:], method: http.MethodPost, path: chat},
		{name: "stored pattern with two spaces", pattern: "POST  " + chat, method: http.MethodPost, path: chat},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The route's group plays no part: none of these is named.
			for _, group := range []Group{Passthrough, OpenAI, Extension, ""} {
				assert.Equal(t, tt.want, Allows([]string{tt.pattern}, group, tt.method, tt.path), "group %q", group)
			}
		})
	}
}

func TestAllowsNeverOpensAdminByPattern(t *testing.T) {
	// No write accepts these; a stored one must still open nothing.
	for _, pattern := range []string{"/admin/*", "/admin/auth-keys", "GET /admin/auth-keys"} {
		assert.False(t, Allows([]string{pattern}, Admin, http.MethodGet, "/admin/auth-keys"), pattern)
	}
	assert.True(t, Allows([]string{"admin"}, Admin, http.MethodGet, "/admin/auth-keys"))
}

func TestAllowsAnyEntry(t *testing.T) {
	seat := []string{"info", "POST /p/openrouter/v1/chat/completions"}
	assert.True(t, Allows(seat, Passthrough, http.MethodPost, "/p/openrouter/v1/chat/completions"))
	assert.True(t, Allows(seat, Info, http.MethodGet, "/v1/models"))
	assert.False(t, Allows(seat, Passthrough, http.MethodGet, "/p/openrouter/v1/models"))
	assert.False(t, Allows(seat, OpenAI, http.MethodPost, "/v1/chat/completions"))
	assert.False(t, Allows(seat, Admin, http.MethodGet, "/admin/auth-keys"))
}

func TestPrivileged(t *testing.T) {
	privileged := []string{"admin", "passthrough", "/p", "/p/openai/*", "POST /p/openrouter/v1/chat/completions"}
	plain := []string{"standard", "openai", "anthropic", "gemini", "mcp", "info", "/v1/files/*", "POST /v1/embeddings", "/pp/x", "/v1/p/x"}
	for _, entry := range privileged {
		assert.True(t, Privileged(entry), entry)
	}
	for _, entry := range plain {
		assert.False(t, Privileged(entry), entry)
	}
	assert.False(t, ReachesPassthrough("admin"))
	assert.True(t, ReachesPassthrough("passthrough"))
	assert.True(t, ReachesPassthrough("GET /p/openai/models"))
	assert.True(t, ReachesPassthrough("GET /%70/openai/models"))
}

func TestCovers(t *testing.T) {
	tests := []struct {
		name   string
		caller []string
		target []string
		want   bool
	}{
		{name: "empty target is covered by empty caller", want: true},
		{name: "empty caller covers nothing", target: []string{"info"}, want: false},
		{name: "standard covers standard", caller: []string{"standard"}, target: []string{"standard"}, want: true},
		{name: "standard covers model and info groups", caller: []string{"standard"}, target: []string{"openai", "anthropic", "gemini", "mcp", "info"}, want: true},
		{name: "standard covers extension and model patterns", caller: []string{"standard"}, target: []string{"POST /v1/embeddings", "/v1/*", "GET /ext/ping"}, want: true},
		{name: "standard does not cover passthrough", caller: []string{"standard"}, target: []string{"passthrough"}, want: false},
		{name: "standard does not cover passthrough pattern", caller: []string{"standard"}, target: []string{"POST /p/openrouter/v1/chat/completions"}, want: false},
		{name: "standard does not cover escaped passthrough pattern", caller: []string{"standard"}, target: []string{"POST /%70/openrouter/v1/chat/completions"}, want: false},
		{name: "standard does not cover admin", caller: []string{"standard"}, target: []string{"admin"}, want: false},
		{name: "individual groups do not synthesize standard", caller: []string{"openai", "anthropic", "gemini", "mcp", "info"}, target: []string{"standard"}, want: false},
		{name: "individual groups do not cover extension route", caller: []string{"openai", "anthropic", "gemini", "mcp", "info"}, target: []string{"GET /ext/ping"}, want: false},

		{name: "admin only covers admin", caller: []string{"admin"}, target: []string{"admin"}, want: true},
		{name: "admin does not cover standard", caller: []string{"admin"}, target: []string{"standard"}, want: false},
		{name: "admin does not cover info", caller: []string{"admin"}, target: []string{"info"}, want: false},
		{name: "admin does not cover passthrough", caller: []string{"admin"}, target: []string{"passthrough"}, want: false},

		{name: "openai covers openai and info", caller: []string{"openai", "admin"}, target: []string{"openai", "info"}, want: true},
		{name: "openai covers openai patterns", caller: []string{"openai"}, target: []string{"POST /v1/chat/completions", "/v1/files/*", "GET /v1/models", "/v1/usage", "GET /v1/auth/verify"}, want: true},
		{name: "openai does not cover anthropic group", caller: []string{"openai"}, target: []string{"anthropic"}, want: false},
		{name: "openai does not cover anthropic messages pattern", caller: []string{"openai"}, target: []string{"POST /v1/messages"}, want: false},
		{name: "openai does not cover escaped anthropic messages pattern", caller: []string{"openai"}, target: []string{"POST /v1/%6dessages"}, want: false},
		{name: "openai alone does not cover /v1/* wildcard", caller: []string{"openai"}, target: []string{"/v1/*"}, want: false},
		{name: "openai and anthropic together cover /v1/* wildcard", caller: []string{"openai", "anthropic"}, target: []string{"/v1/*"}, want: true},
		{name: "openai does not cover gemini pattern", caller: []string{"openai"}, target: []string{"/v1beta/*"}, want: false},
		{name: "openai does not cover mcp pattern", caller: []string{"openai"}, target: []string{"/mcp"}, want: false},

		{name: "anthropic covers messages patterns and info", caller: []string{"anthropic"}, target: []string{"info", "POST /v1/messages", "/v1/messages/*"}, want: true},
		{name: "gemini covers v1beta patterns and info", caller: []string{"gemini"}, target: []string{"info", "/v1beta/models", "/v1beta/*"}, want: true},
		{name: "mcp covers mcp patterns and info", caller: []string{"mcp"}, target: []string{"info", "/mcp", "/mcp/*"}, want: true},
		{name: "info covers info routes only", caller: []string{"info"}, target: []string{"/v1/models", "/v1/models/*", "/v1/usage", "/v1/auth/verify"}, want: true},
		{name: "info does not cover /v1/auth/*", caller: []string{"info"}, target: []string{"/v1/auth/*"}, want: false},
		{name: "info does not cover /v1/usage/*", caller: []string{"info"}, target: []string{"/v1/usage/*"}, want: false},
		{name: "info does not cover embeddings", caller: []string{"info"}, target: []string{"POST /v1/embeddings"}, want: false},

		{name: "passthrough covers passthrough group and /p patterns", caller: []string{"passthrough"}, target: []string{"passthrough", "/p/openai/*", "POST /p/openrouter/v1/chat/completions"}, want: true},
		{name: "passthrough pattern does not cover passthrough group", caller: []string{"/p/*"}, target: []string{"passthrough"}, want: false},
		{name: "pattern does not cover named group", caller: []string{"/v1/*", "/mcp", "/mcp/*"}, target: []string{"mcp"}, want: false},

		{name: "any-method pattern covers specific method", caller: []string{"/v1/embeddings"}, target: []string{"POST /v1/embeddings"}, want: true},
		{name: "specific method does not cover any-method pattern", caller: []string{"POST /v1/embeddings"}, target: []string{"/v1/embeddings"}, want: false},
		{name: "specific method does not cover another method", caller: []string{"POST /v1/embeddings"}, target: []string{"GET /v1/embeddings"}, want: false},
		{name: "trailing wildcard covers deeper path", caller: []string{"/p/openrouter/*"}, target: []string{"POST /p/openrouter/v1/chat/completions"}, want: true},
		{name: "trailing wildcard covers itself", caller: []string{"/p/openrouter/*"}, target: []string{"/p/openrouter/*"}, want: true},
		{name: "trailing wildcard does not cover parent without segment below", caller: []string{"/p/openrouter/*"}, target: []string{"/p/openrouter"}, want: false},
		{name: "single wildcard covers literal segment", caller: []string{"POST /p/*/v1/chat/completions"}, target: []string{"POST /p/openrouter/v1/chat/completions"}, want: true},
		{name: "literal segment does not cover single wildcard", caller: []string{"POST /p/openrouter/v1/chat/completions"}, target: []string{"POST /p/*/v1/chat/completions"}, want: false},
		{name: "fixed-depth wildcard does not cover trailing wildcard", caller: []string{"/v1/files/*/content"}, target: []string{"/v1/files/*"}, want: false},
		{name: "trailing wildcard covers fixed-depth wildcard below it", caller: []string{"/v1/files/*"}, target: []string{"/v1/files/*/content"}, want: true},

		{name: "invalid target entry is not covered by standard", caller: []string{"standard"}, target: []string{"bogus"}, want: false},
		{name: "preserved unknown entry covers itself", caller: []string{"realtime"}, target: []string{"realtime"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Covers(tt.caller, tt.target))
		})
	}
}

func TestPrivilegedChange(t *testing.T) {
	tests := []struct {
		name        string
		before      []string
		after       []string
		wantAdded   []string
		wantRemoved bool
	}{
		{name: "plain entries only", before: []string{"standard"}, after: []string{"openai", "POST /v1/embeddings"}},
		{name: "privileged entries kept", before: []string{"standard", "admin", "/p/openai/*"}, after: []string{"gemini", "admin", "/p/openai/*"}},
		{name: "admin added", before: []string{"standard"}, after: []string{"standard", "admin"}, wantAdded: []string{"admin"}},
		{name: "new key", after: []string{"standard", "passthrough"}, wantAdded: []string{"passthrough"}},
		{name: "admin removed", before: []string{"standard", "admin"}, after: []string{"standard"}, wantRemoved: true},
		{name: "passthrough narrowed to a path", before: []string{"passthrough"}, after: []string{"POST /p/openai/v1/responses"}, wantAdded: []string{"POST /p/openai/v1/responses"}, wantRemoved: true},
		{name: "pattern swapped", before: []string{"/p/openai/*"}, after: []string{"/p/anthropic/*"}, wantAdded: []string{"/p/anthropic/*"}, wantRemoved: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			added, removed := PrivilegedChange(tt.before, tt.after)
			assert.Equal(t, tt.wantAdded, added)
			assert.Equal(t, tt.wantRemoved, removed)
		})
	}
}

func TestLegacyFlags(t *testing.T) {
	tests := []struct {
		access          []string
		wantDashboard   bool
		wantPassthrough bool
	}{
		{access: []string{"standard"}},
		{access: []string{"standard", "admin"}, wantDashboard: true},
		{access: []string{"passthrough"}, wantPassthrough: true},
		{access: []string{"openai", "passthrough", "admin"}, wantDashboard: true, wantPassthrough: true},
		// Part of the passthrough routes is not the passthrough flag.
		{access: []string{"standard", "/p/openai/*", "POST /p/openrouter/v1/chat/completions"}},
	}
	for _, tt := range tests {
		dashboard, passthrough := Flags(tt.access)
		assert.Equal(t, tt.wantDashboard, dashboard, "dashboard flag of %v", tt.access)
		assert.Equal(t, tt.wantPassthrough, passthrough, "passthrough flag of %v", tt.access)
	}
}

func TestStored(t *testing.T) {
	tests := []struct {
		name        string
		access      []string
		dashboard   bool
		passthrough bool
		want        []string
	}{
		{name: "record without a list", want: []string{"standard"}},
		{name: "record without a list, both flags", dashboard: true, passthrough: true, want: []string{"standard", "passthrough", "admin"}},
		{name: "record without a list, dashboard flag", dashboard: true, want: []string{"standard", "admin"}},
		{name: "record without a list, passthrough flag", passthrough: true, want: []string{"standard", "passthrough"}},
		{name: "list with its flags", access: []string{"openai", "passthrough", "admin"}, dashboard: true, passthrough: true, want: []string{"openai", "passthrough", "admin"}},
		{name: "narrowed passthrough has no flag", access: []string{"POST /p/openrouter/v1/chat/completions"}, want: []string{"POST /p/openrouter/v1/chat/completions"}},
		{name: "unknown entries are kept, so they open nothing", access: []string{"realtime"}, want: []string{"realtime"}},
		{name: "a flag alone grants nothing to a key with a list", access: []string{"openai"}, dashboard: true, passthrough: true, want: []string{"openai"}},
		{name: "dashboard flag revoked by an older version", access: []string{"standard", "passthrough", "admin"}, passthrough: true, want: []string{"standard", "passthrough"}},
		{name: "passthrough flag revoked by an older version", access: []string{"standard", "passthrough", "admin"}, dashboard: true, want: []string{"standard", "admin"}},
		{name: "passthrough revoked by an older version takes the patterns under /p", access: []string{"info", "passthrough", "POST /p/openrouter/v1/chat/completions", "/v1/files/*"}, want: []string{"info", "/v1/files/*"}},
		{name: "nothing left is no access, not the default", access: []string{"admin"}, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := append([]string(nil), tt.access...)
			got := Stored(stored, tt.dashboard, tt.passthrough)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.access, stored, "the stored list is not changed in place")
		})
	}
	assert.False(t, Allows(Stored([]string{"admin"}, false, false), OpenAI, http.MethodPost, "/v1/chat/completions"))
}

func TestGrantAndRevoke(t *testing.T) {
	seat := "POST /p/openrouter/v1/chat/completions"
	tests := []struct {
		name   string
		access []string
		group  Group
		grant  bool
		want   []string
	}{
		{name: "grant admin", access: []string{"standard"}, group: Admin, grant: true, want: []string{"standard", "admin"}},
		{name: "grant admin before patterns", access: []string{"openai", "/v1/files/*"}, group: Admin, grant: true, want: []string{"openai", "admin", "/v1/files/*"}},
		{name: "grant passthrough before admin", access: []string{"standard", "admin", "GET /v1/files"}, group: Passthrough, grant: true, want: []string{"standard", "passthrough", "admin", "GET /v1/files"}},
		{name: "grant what is held", access: []string{"standard", "admin"}, group: Admin, grant: true, want: []string{"standard", "admin"}},
		{name: "grant passthrough keeps its patterns", access: []string{"info", seat}, group: Passthrough, grant: true, want: []string{"info", "passthrough", seat}},
		{name: "revoke admin", access: []string{"standard", "passthrough", "admin"}, group: Admin, want: []string{"standard", "passthrough"}},
		{name: "revoke what is not held", access: []string{"standard"}, group: Admin, want: []string{"standard"}},
		{name: "revoke passthrough takes the patterns under /p", access: []string{"info", "passthrough", seat, "/p/openai/*", "/v1/files/*"}, group: Passthrough, want: []string{"info", "/v1/files/*"}},
		{name: "revoke the only entry", access: []string{seat}, group: Passthrough, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := append([]string(nil), tt.access...)
			var got []string
			if tt.grant {
				got = Grant(before, tt.group)
			} else {
				got = Revoke(before, tt.group)
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.access, before, "the list is not changed in place")
			if len(got) > 0 {
				canonical, err := Normalize(got)
				require.NoError(t, err)
				assert.Equal(t, canonical, got, "the result is canonical")
			}
		})
	}
}

func TestFromFlagsIsCanonical(t *testing.T) {
	for _, dashboard := range []bool{false, true} {
		for _, passthrough := range []bool{false, true} {
			access := FromFlags(dashboard, passthrough)
			canonical, err := Normalize(access)
			require.NoError(t, err)
			assert.Equal(t, canonical, access)
			gotDashboard, gotPassthrough := Flags(access)
			assert.Equal(t, dashboard, gotDashboard)
			assert.Equal(t, passthrough, gotPassthrough)
		}
	}
}
