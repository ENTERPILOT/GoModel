package presidio

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/enterpilot/gomodel/pluginapi"
	"github.com/enterpilot/gomodel/pluginapi/plugintest"
	"github.com/stretchr/testify/require"
)

var idPattern = regexp.MustCompile(`^<[A-Z_]+_[a-z2-7]{12}>$`)

func mustFormat(t *testing.T, format string) *placeholderFormat {
	t.Helper()
	f, err := parsePlaceholderFormat(format)
	require.NoError(t, err)
	return f
}

func TestPlaceholderIDFormatErrors(t *testing.T) {
	tests := []struct {
		name   string
		format string
		want   string
	}{
		{"both tokens", "<{entity}_{n}_{id}>", "must use {n} or {id}, not both"},
		{"id twice", "<{entity}_{id}_{id}>", "must contain {entity} and {id} once each"},
		{"adjacent id", "[{entity}{id}]", "must separate {entity} and {id}"},
		{"adjacent id first", "[{id}{entity}]", "must separate {entity} and {id}"},
		{"id without entity", "<USER_{id}>", "must contain {entity} and {id} once each"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parsePlaceholderFormat(tt.format)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestPlaceholderIDNeedsSalt(t *testing.T) {
	for _, tt := range []struct{ name, cfg, want string }{
		{"no salt", `{"placeholder_format": "<{entity}_{id}>"}`, "needs id_salt"},
		{"short salt", `{"placeholder_format": "<{entity}_{id}>", "id_salt": "short"}`, "needs id_salt"},
		{"numbered format needs none", `{"placeholder_format": "<{entity}_{n}>"}`, ""},
		{"wrong type is an error with the numbered format too", `{"id_salt": 123}`, "id_salt"},
		{"eight wide characters are eight", `{"placeholder_format": "<{entity}_{id}>", "id_salt": "éééééééé"}`, "needs id_salt"},
		{"sixteen wide characters are sixteen", `{"placeholder_format": "<{entity}_{id}>", "id_salt": "éééééééééééééééé"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := New().Init(context.Background(), json.RawMessage(tt.cfg), plugintest.NewHost())
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// Surrounding whitespace of a pasted salt is not part of the key: instances
// that mean to share a salt do share it.
func TestPlaceholderIDSaltIsTrimmed(t *testing.T) {
	s, err := decodeConfig(json.RawMessage(`{"placeholder_format": "<{entity}_{id}>", "id_salt": " 0123456789abcdef0123\n"}`))
	require.NoError(t, err)
	require.Equal(t, "0123456789abcdef0123", string(s.idSalt))
}

// The ID depends on the value, the entity type, and the salt only.
func TestPlaceholderIDIsKeyedHash(t *testing.T) {
	a := newMapping(mustFormat(t, "<{entity}_{id}>"), []byte("0123456789abcdef0123"))
	b := newMapping(mustFormat(t, "<{entity}_{id}>"), []byte("ffffffffffffffffffff"))
	x := a.placeholder("PERSON", "Ann", userGrant)
	require.Regexp(t, idPattern, x)
	require.Equal(t, x, a.placeholder("PERSON", "Ann", userGrant), "same value, same ID")
	require.NotEqual(t, x, a.placeholder("PERSON", "Ben", userGrant), "other value, other ID")
	require.NotEqual(t, x, a.placeholder("EMAIL_ADDRESS", "Ann", userGrant), "other type, other ID")
	require.NotEqual(t, x, b.placeholder("PERSON", "Ann", userGrant), "other salt, other ID")
}

// A placeholder a client carries back into a later request resolves again:
// the ID depends on the value and the salt, not on the request.
func TestPlaceholderIDStableAcrossRequests(t *testing.T) {
	salt := []byte("0123456789abcdef0123")
	first := newMapping(mustFormat(t, "<{entity}_{id}>"), salt)
	first.placeholder("PERSON", "Zoe", userGrant)
	x := first.placeholder("PERSON", "Ann", userGrant)
	second := newMapping(mustFormat(t, "<{entity}_{id}>"), salt)
	y := second.placeholder("PERSON", "Ann", userGrant)
	require.Equal(t, x, y)
	out, n := second.restore(x, defaultRoles)
	require.Equal(t, 1, n)
	require.Equal(t, "Ann", out)
}

// Placeholder-shaped text already in the request never changes an ID, unlike
// a number, which allocation skips when the text already holds it.
func TestPlaceholderIDIgnoresReservedText(t *testing.T) {
	m := newMapping(mustFormat(t, "<{entity}_{id}>"), []byte("0123456789abcdef0123"))
	m.reserve("<PERSON_aaaaaaaaaaaa>")
	require.Len(t, m.taken, 1)
	fresh := newMapping(mustFormat(t, "<{entity}_{id}>"), []byte("0123456789abcdef0123"))
	x := m.placeholder("PERSON", "Ann", userGrant)
	require.Equal(t, fresh.placeholder("PERSON", "Ann", userGrant), x, "reserved text changes nothing")
	require.NotEqual(t, "<PERSON_AAAAAAAAAAAA>", m.format.key(x))
}

// Models and renderers change how a placeholder is spelled; restore still
// finds it, and never an ID nobody mapped.
func TestRestoreFindsHashedPlaceholderVariants(t *testing.T) {
	m := newMapping(mustFormat(t, "<{entity}_{id}>"), []byte("0123456789abcdef0123"))
	p := m.placeholder("PERSON", "Ann", userGrant)
	id := p[len("<PERSON_") : len(p)-1]
	tests := []struct{ name, in, want string }{
		{"exact", "Hi " + p + ".", "Hi Ann."},
		{"case", "Hi <PERSON_" + strings.ToUpper(id) + ">.", "Hi Ann."},
		{"markdown", `Hi \<PERSON\_` + id + `\>.`, "Hi Ann."},
		{"html", "Hi &lt;PERSON_" + id + "&gt;.", "Hi Ann."},
		{"json escaped", `{"name":"\u003cPERSON_` + id + `\u003e"}`, `{"name":"Ann"}`},
		{"made-up id", "Hi <PERSON_zzzzzzzzzzzz>.", "Hi <PERSON_zzzzzzzzzzzz>."},
		{"wrong length", "Hi <PERSON_" + id[:11] + ">.", "Hi <PERSON_" + id[:11] + ">."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			if tt.name == "json escaped" {
				got, _ = m.restoreJSON(tt.in, defaultRoles)
			} else {
				got, _ = m.restore(tt.in, defaultRoles)
			}
			require.Equal(t, tt.want, got)
		})
	}
}

// Turn two repeats turn one's assistant reply (restored) and names the same
// person: both get the ID of turn one, and the reply restores.
func TestHashedIDsAcrossTurns(t *testing.T) {
	a := newAnalyzer(t, "Ann")
	cfg := `{"placeholder_format":"<{entity}_{id}>","id_salt":"0123456789abcdef0123","restore":true}`
	prompt := newPlugin(t, a, cfg)
	restore := newPlugin(t, a, cfg)

	x := plugintest.Exchange(plugintest.Prompt(plugintest.Text(pluginapi.RoleUser, "m1", "Call Ann.")), nil)
	_, err := prompt.OnPrompt(context.Background(), x)
	require.NoError(t, err)
	first := x.Prompt.Message("m1").Text()
	require.Regexp(t, `<PERSON_[a-z2-7]{12}>`, first)

	x.Response = plugintest.Completion("Hi " + placeholderIn(first) + "!")
	_, err = restore.OnResponse(context.Background(), x)
	require.NoError(t, err)
	require.Equal(t, "Hi Ann!", x.Response.Text(0))

	// Turn two: the replayed reply is the restored text, the user names Ann again.
	y := plugintest.Exchange(plugintest.Prompt(
		plugintest.Text(pluginapi.RoleUser, "u2", "Call Ann."),
		plugintest.Text(pluginapi.RoleAssistant, "a1", "Hi Ann!")), nil)
	_, err = prompt.OnPrompt(context.Background(), y)
	require.NoError(t, err)
	require.Equal(t, placeholderIn(first), placeholderIn(y.Prompt.Message("u2").Text()))
	require.Equal(t, placeholderIn(first), placeholderIn(y.Prompt.Message("a1").Text()), "the replayed reply gets the ID of turn one")
}

// The scope decides who shares IDs: with user_path every client's key is
// derived from the salt and its path, so the same value has different IDs
// for different clients and the same ID within one; a request without a
// path (the master key) is its own client. With instance nothing changes.
func TestPlaceholderIDSaltScope(t *testing.T) {
	for _, tt := range []struct{ name, cfg, want string }{
		{"unknown scope", `{"id_salt_scope": "tenant"}`, "id_salt_scope must be instance or user_path"},
		{"wrong type", `{"id_salt_scope": 1}`, "id_salt_scope"},
		{"numbered format needs no salt, whatever the scope", `{"placeholder_format": "<{entity}_{n}>", "id_salt_scope": "user_path"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := New().Init(context.Background(), json.RawMessage(tt.cfg), plugintest.NewHost())
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}

	hashed := `{"placeholder_format":"<{entity}_{id}>","id_salt":"0123456789abcdef0123","id_salt_scope":"user_path"}`
	s, err := decodeConfig(json.RawMessage(hashed))
	require.NoError(t, err)
	a, b, root := s.idSaltFor("/kunde-a"), s.idSaltFor("/kunde-b"), s.idSaltFor("")
	require.NotEqual(t, s.idSalt, a, "the salt itself is never a client's key")
	require.Equal(t, a, s.idSaltFor("/kunde-a"), "same path, same key")
	require.NotEqual(t, a, b, "other client, other key")
	require.NotEqual(t, a, root, "no path is a client of its own")
	require.NotEqual(t, b, root)
	instance, err := decodeConfig(json.RawMessage(`{"placeholder_format":"<{entity}_{id}>","id_salt":"0123456789abcdef0123","id_salt_scope":"instance"}`))
	require.NoError(t, err)
	require.Equal(t, instance.idSalt, instance.idSaltFor("/kunde-a"), "instance scope ignores the path")
	require.Equal(t, instance.idSalt, instance.idSaltFor("/kunde-b"))
}

// Two clients on one instance, keyed per user path: each restores its own
// placeholders and never the other's.
func TestHashedIDsPerUserPath(t *testing.T) {
	analyzer := newAnalyzer(t, "Ann")
	cfg := `{"placeholder_format":"<{entity}_{id}>","id_salt":"0123456789abcdef0123","id_salt_scope":"user_path","restore":true}`
	p := newPlugin(t, analyzer, cfg)

	ask := func(path string) (*pluginapi.Exchange, string) {
		t.Helper()
		x := plugintest.Exchange(plugintest.Prompt(plugintest.Text(pluginapi.RoleUser, "m1", "Call Ann.")), nil)
		x.Meta.UserPath = path
		_, err := p.OnPrompt(context.Background(), x)
		require.NoError(t, err)
		return x, placeholderIn(x.Prompt.Message("m1").Text())
	}
	xa, ida := ask("/kunde-a")
	xb, idb := ask("/kunde-b")
	require.Regexp(t, idPattern, ida)
	require.NotEqual(t, ida, idb, "the same person is a different placeholder for the other client")

	xa.Response = plugintest.Completion("Hi " + ida + "!")
	_, err := p.OnResponse(context.Background(), xa)
	require.NoError(t, err)
	require.Equal(t, "Hi Ann!", xa.Response.Text(0), "the client gets its value")

	xb.Response = plugintest.Completion("Hi " + ida + " and " + idb + "!")
	_, err = p.OnResponse(context.Background(), xb)
	require.NoError(t, err)
	require.Equal(t, "Hi "+ida+" and Ann!", xb.Response.Text(0), "the other client's placeholder is not this client's and stays; its own is restored")
}

func placeholderIn(text string) string {
	i, j := strings.Index(text, "<PERSON_"), strings.Index(text, ">")
	if i < 0 || j < i {
		return ""
	}
	return text[i : j+1]
}
