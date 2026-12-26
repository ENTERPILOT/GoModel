package providers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCredentialStore_RoundTrip(t *testing.T) {
	runCredentialStoreSuite(t, func(t *testing.T, store CredentialStore) {
		ctx := context.Background()
		sessionStickyKeys := false
		billable := false
		circuitBreakerEnabled := false

		cred := ManagedProviderCredential{
			Name:                     "my-vertex",
			Type:                     "gemini",
			APIKeys:                  []string{"sk-one", "sk-two"},
			SessionStickyKeys:        &sessionStickyKeys,
			Billable:                 &billable,
			CircuitBreakerEnabled:    &circuitBreakerEnabled,
			BaseURL:                  "https://api.example.com/v1",
			APIVersion:               "2024-01-01",
			Backend:                  "vertex",
			AuthType:                 "service_account",
			APIMode:                  "responses",
			VertexProject:            "proj",
			VertexLocation:           "us-central1",
			ServiceAccountFile:       "/etc/sa.json",
			ServiceAccountJSON:       `{"type":"service_account"}`,
			ServiceAccountJSONBase64: "eyJ0eXBlIjoic2VydmljZV9hY2NvdW50In0=",
			GCPScope:                 "https://www.googleapis.com/auth/cloud-platform",
			ProxyURL:                 "socks5://user:pass@proxy.internal:1080",
			APIKeyProxyURLs:          []string{"", "socks5://user:pass@10.0.0.2:1080"},
			Models:                   []string{"gemini-2.5-pro", "gemini-2.5-flash"},
			Enabled:                  true,
		}
		require.NoError(t, store.Upsert(ctx, cred))

		got, err := store.Get(ctx, "my-vertex")
		require.NoError(t, err)
		// Secrets come back raw: the store is the only place they live and the
		// admin API redacts them on the way out, not on the way in.
		require.Equal(t, []string{"sk-one", "sk-two"}, got.APIKeys)
		require.Equal(t, cred.ServiceAccountJSON, got.ServiceAccountJSON)
		require.Equal(t, cred.ServiceAccountJSONBase64, got.ServiceAccountJSONBase64)
		require.NotNil(t, got.SessionStickyKeys)
		require.False(t, *got.SessionStickyKeys)
		require.NotNil(t, got.Billable)
		require.False(t, *got.Billable)
		require.NotNil(t, got.CircuitBreakerEnabled)
		require.False(t, *got.CircuitBreakerEnabled)
		require.False(t, got.CreatedAt.IsZero())
		require.False(t, got.UpdatedAt.IsZero(), "Get() timestamps = (%v, %v), want both stamped", got.CreatedAt, got.UpdatedAt)

		want := cred
		want.CreatedAt, want.UpdatedAt = got.CreatedAt, got.UpdatedAt
		want.rowVersion = got.rowVersion
		require.Equal(t, want, *got)

		// Upsert again with a changed field; CreatedAt must be preserved by the
		// caller passing it back (the store itself always stamps UpdatedAt).
		cred.BaseURL = "https://api.example.com/v2"
		cred.CircuitBreakerEnabled = new(true)
		cred.CreatedAt = got.CreatedAt
		require.NoError(t, store.Upsert(ctx, cred))

		updated, err := store.Get(ctx, "my-vertex")
		require.NoError(t, err)
		require.Equal(t, "https://api.example.com/v2", updated.BaseURL)
		require.NotNil(t, updated.CircuitBreakerEnabled)
		require.True(t, *updated.CircuitBreakerEnabled)
		require.True(t, updated.CreatedAt.Equal(got.CreatedAt), "updated.CreatedAt = %v, want unchanged %v", updated.CreatedAt, got.CreatedAt)
		require.False(t, updated.UpdatedAt.Before(got.UpdatedAt), "updated.UpdatedAt = %v, want >= %v", updated.UpdatedAt, got.UpdatedAt)

		list, err := store.List(ctx)
		require.NoError(t, err)
		require.Len(t, list, 1)
		require.Equal(t, *updated, list[0])

		require.NoError(t, store.Delete(ctx, "my-vertex"))
		_, err = store.Get(ctx, "my-vertex")
		require.ErrorIs(t, err, ErrCredentialNotFound)
		require.ErrorIs(t, store.Delete(ctx, "my-vertex"), ErrCredentialNotFound)

		list, err = store.List(ctx)
		require.NoError(t, err)
		require.NotNil(t, list)
		require.Empty(t, list)
	})
}

func TestCredentialStore_Defaults(t *testing.T) {
	runCredentialStoreSuite(t, func(t *testing.T, store CredentialStore) {
		ctx := context.Background()

		// A keyless provider with nothing but a name and type.
		require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{Name: "ollama", Type: "ollama"}))

		got, err := store.Get(ctx, "ollama")
		require.NoError(t, err)
		require.Nil(t, got.APIKeys)
		require.Nil(t, got.Models)
		require.NotNil(t, got.SessionStickyKeys, "nil SessionStickyKeys means enabled and is stored as such")
		require.True(t, *got.SessionStickyKeys)
		require.Nil(t, got.CircuitBreakerEnabled, "nil CircuitBreakerEnabled means the provider inherits the global setting")
		require.False(t, got.Enabled)
		require.Empty(t, got.BaseURL)

		// Empty slices read back as nil, like never set.
		require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{Name: "ollama", Type: "ollama", APIKeys: []string{}, Models: []string{}}))
		got, err = store.Get(ctx, "ollama")
		require.NoError(t, err)
		require.Nil(t, got.APIKeys)
		require.Nil(t, got.Models)
	})
}

func TestCredentialStore_UpsertCAS(t *testing.T) {
	runCredentialStoreSuite(t, func(t *testing.T, store CredentialStore) {
		ctx := context.Background()
		cas, ok := store.(credentialCASStore)
		require.True(t, ok)

		require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{Name: "flaky", Type: "openai", APIKeys: []string{"sk-one"}, Enabled: true}))
		current, err := store.Get(ctx, "flaky")
		require.NoError(t, err)
		require.Positive(t, current.rowVersion)

		update := *current
		update.BaseURL = "https://api.example.com/v2"
		require.NoError(t, cas.UpsertCAS(ctx, update, current))
		updated, err := store.Get(ctx, "flaky")
		require.NoError(t, err)
		require.Equal(t, "https://api.example.com/v2", updated.BaseURL)
		require.Equal(t, current.rowVersion+1, updated.rowVersion)

		// The first version no longer matches after the accepted update.
		stale := *current
		stale.BaseURL = "https://stale.example.com"
		require.ErrorIs(t, cas.UpsertCAS(ctx, stale, current), ErrCredentialConflict)
		unchanged, err := store.Get(ctx, "flaky")
		require.NoError(t, err)
		require.Equal(t, updated, unchanged)

		require.NoError(t, cas.UpsertCAS(ctx, ManagedProviderCredential{Name: "new", Type: "openai"}, nil))
		require.ErrorIs(t, cas.UpsertCAS(ctx, ManagedProviderCredential{Name: "new", Type: "openai"}, nil), ErrCredentialConflict)
	})
}

func TestCredentialStore_UpsertClearsLists(t *testing.T) {
	runCredentialStoreSuite(t, func(t *testing.T, store CredentialStore) {
		ctx := context.Background()
		require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{
			Name:    "my-openai",
			Type:    "openai",
			APIKeys: []string{"sk-one"},
			Models:  []string{"gpt-4o"},
			Enabled: true,
		}))

		// Upsert replaces the row rather than merging: dropping the lists must
		// not leave the previous values behind.
		require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{Name: "my-openai", Type: "openai", Enabled: false}))

		got, err := store.Get(ctx, "my-openai")
		require.NoError(t, err)
		require.Nil(t, got.APIKeys)
		require.Nil(t, got.Models)
		require.False(t, got.Enabled)
	})
}

func TestCredentialStore_NameIsTrimmed(t *testing.T) {
	runCredentialStoreSuite(t, func(t *testing.T, store CredentialStore) {
		ctx := context.Background()
		require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{Name: "  padded ", Type: "openai", Enabled: true}))

		got, err := store.Get(ctx, "padded")
		require.NoError(t, err)
		require.Equal(t, "padded", got.Name)
		got, err = store.Get(ctx, " padded  ")
		require.NoError(t, err)
		require.Equal(t, "padded", got.Name)

		require.NoError(t, store.Delete(ctx, " padded "))
		_, err = store.Get(ctx, "padded")
		require.ErrorIs(t, err, ErrCredentialNotFound)
	})
}

func TestCredentialStore_GetMissing(t *testing.T) {
	runCredentialStoreSuite(t, func(t *testing.T, store CredentialStore) {
		_, err := store.Get(context.Background(), "missing")
		require.ErrorIs(t, err, ErrCredentialNotFound)
	})
}

func TestCredentialStore_ListOrdersByName(t *testing.T) {
	runCredentialStoreSuite(t, func(t *testing.T, store CredentialStore) {
		ctx := context.Background()

		for _, name := range []string{"zeta", "alpha", "mid"} {
			require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{Name: name, Type: "openai", Enabled: true}))
		}

		list, err := store.List(ctx)
		require.NoError(t, err)
		require.Len(t, list, 3)

		names := make([]string, 0, len(list))
		for _, cred := range list {
			names = append(names, cred.Name)
		}
		require.Equal(t, []string{"alpha", "mid", "zeta"}, names)
	})
}
