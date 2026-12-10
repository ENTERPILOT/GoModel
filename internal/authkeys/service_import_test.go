package authkeys

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const liteLLMToken = "sk-Zx9v2Qm7Lp4Tn8Wb1Kc6Hd"

func importLiteLLMKey(t *testing.T, service *Service, input ImportInput) *View {
	t.Helper()
	if input.Name == "" {
		input.Name = "search-team"
	}
	if input.ImportedFrom == "" {
		input.ImportedFrom = ImportedFromLiteLLM
	}
	if input.SecretHash == "" {
		input.SecretHash = hashSecret(liteLLMToken)
	}
	view, _, err := service.Import(context.Background(), input)
	require.NoError(t, err)
	require.NotNil(t, view)
	return view
}

func TestServiceImportAuthenticatesTheOldToken(t *testing.T) {
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)

	view := importLiteLLMKey(t, service, ImportInput{
		Name:          "search-team",
		UserPath:      "/acme/search",
		Labels:        []string{"team-search"},
		AllowedModels: []string{"gpt-4o"},
		RedactedValue: "sk-...k6Hd",
	})
	assert.Equal(t, ImportedFromLiteLLM, view.ImportedFrom)
	assert.Equal(t, "sk-...k6Hd", view.RedactedValue)
	assert.True(t, view.Active)

	// The key survives a reload from storage, as after a restart.
	require.NoError(t, service.Refresh(context.Background()))

	got, err := service.Authenticate(context.Background(), liteLLMToken)
	require.NoError(t, err)
	assert.Equal(t, view.ID, got.ID)
	assert.Equal(t, "/acme/search", got.UserPath)
	assert.Equal(t, []string{"team-search"}, got.Labels)
	assert.Equal(t, []string{"gpt-4o"}, got.AllowedModels)
}

func TestServiceAuthenticateMatchesOnlyTheTokensOwnFormat(t *testing.T) {
	now := time.Now().UTC()
	// A GoModel key whose secret hash equals the SHA-256 of a LiteLLM-style
	// token, and an imported key whose hash equals the SHA-256 of a GoModel
	// secret: neither may be reached with the other format's token.
	native := AuthKey{ID: "native", Name: "native", SecretHash: hashSecret("sk-native"), Enabled: true, CreatedAt: now, UpdatedAt: now}
	imported := AuthKey{ID: "imported", Name: "imported", SecretHash: hashSecret("sk-imported"), ImportedFrom: ImportedFromLiteLLM, Enabled: true, CreatedAt: now, UpdatedAt: now}
	service, err := NewService(newTestStore(native, imported))
	require.NoError(t, err)
	require.NoError(t, service.Refresh(context.Background()))

	for _, token := range []string{"sk-native", DefaultTokenPrefix + "sk-imported", "sk-", "Zx9v2Qm7Lp4Tn8Wb1Kc6Hd", ""} {
		_, err := service.Authenticate(context.Background(), token)
		require.ErrorIs(t, err, ErrInvalidToken, "token %q", token)
	}

	got, err := service.Authenticate(context.Background(), DefaultTokenPrefix+"sk-native")
	require.NoError(t, err)
	assert.Equal(t, "native", got.ID)
	got, err = service.Authenticate(context.Background(), " sk-imported ")
	require.NoError(t, err)
	assert.Equal(t, "imported", got.ID)
}

func TestServiceImportedKeyCanBeDeactivated(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)
	view := importLiteLLMKey(t, service, ImportInput{})

	require.NoError(t, service.Deactivate(context.Background(), view.ID))

	_, err = service.Authenticate(context.Background(), liteLLMToken)
	require.ErrorIs(t, err, ErrInactive)
}

func TestServiceImportUpdatesAnEarlierImport(t *testing.T) {
	ctx := context.Background()
	service, err := NewService(newTestStore())
	require.NoError(t, err)
	first := importLiteLLMKey(t, service, ImportInput{
		Name: "old", UserPath: "/old", Labels: []string{"a"}, AllowedModels: []string{"gpt-4o", "smart"}})
	_, err = service.UpdateDashboardAccess(ctx, first.ID, true, nil)
	require.NoError(t, err)
	_, err = service.UpdatePassthroughAccess(ctx, first.ID, true, nil)
	require.NoError(t, err)

	view, outcome, err := service.Import(ctx, ImportInput{
		Name: "new", UserPath: "/new", AllowedModels: []string{"gpt-4o"},
		ImportedFrom: ImportedFromLiteLLM,
		SecretHash:   strings.ToUpper(hashSecret(liteLLMToken)),
	})
	require.NoError(t, err)
	assert.Equal(t, ImportUpdated, outcome)
	assert.Equal(t, first.ID, view.ID)
	assert.Equal(t, "new", view.Name)
	assert.Equal(t, "/new", view.UserPath)
	assert.Nil(t, view.Labels)
	assert.Equal(t, []string{"gpt-4o"}, view.AllowedModels, "a model LiteLLM removed is removed here too")
	assert.True(t, view.DashboardAccess, "dashboard access granted in GoModel is kept")
	assert.True(t, view.PassthroughAccess, "passthrough access granted in GoModel is kept")
	assert.Equal(t, 1, service.Total())

	require.NoError(t, service.Refresh(ctx))
	got, err := service.Authenticate(ctx, liteLLMToken)
	require.NoError(t, err)
	assert.Equal(t, "/new", got.UserPath, "the update is stored, not only cached")
}

func TestServiceImportDisabledKey(t *testing.T) {
	ctx := context.Background()
	service, err := NewService(newTestStore())
	require.NoError(t, err)
	disabled := ImportInput{Name: "k", ImportedFrom: ImportedFromLiteLLM, SecretHash: hashSecret(liteLLMToken), Disabled: true}

	view, outcome, err := service.Import(ctx, disabled)
	require.NoError(t, err)
	assert.Equal(t, ImportSkipped, outcome)
	assert.Nil(t, view)
	assert.Zero(t, service.Total(), "a key that was never imported is not created just to be disabled")

	importLiteLLMKey(t, service, ImportInput{})
	view, outcome, err = service.Import(ctx, disabled)
	require.NoError(t, err)
	assert.Equal(t, ImportUpdated, outcome)
	assert.False(t, view.Active)
	_, err = service.Authenticate(ctx, liteLLMToken)
	require.ErrorIs(t, err, ErrInactive)

	view, _, err = service.Import(ctx, ImportInput{Name: "k", ImportedFrom: ImportedFromLiteLLM, SecretHash: hashSecret(liteLLMToken)})
	require.NoError(t, err)
	assert.False(t, view.Active, "a re-import never reactivates a deactivated key")
}

func TestServiceImportDisabledKeyAnotherInstanceStored(t *testing.T) {
	now := time.Now().UTC()
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	// Another replica imported the key after this one last refreshed.
	store.keys["elsewhere"] = AuthKey{ID: "elsewhere", Name: "elsewhere", SecretHash: hashSecret(liteLLMToken), ImportedFrom: ImportedFromLiteLLM, Enabled: true, CreatedAt: now, UpdatedAt: now}

	view, outcome, err := service.Import(context.Background(), ImportInput{
		Name: "k", ImportedFrom: ImportedFromLiteLLM, SecretHash: hashSecret(liteLLMToken), Disabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, ImportUpdated, outcome)
	assert.False(t, view.Active)
	assert.False(t, store.keys["elsewhere"].Enabled, "the deactivation is stored")
}

func TestServiceImportDisabledKeyKeepsItsFields(t *testing.T) {
	ctx := context.Background()
	service, err := NewService(newTestStore())
	require.NoError(t, err)
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	first := importLiteLLMKey(t, service, ImportInput{
		Name: "k", UserPath: "/team/k", AllowedModels: []string{"gpt-4o"}, ExpiresAt: &expires})

	view, _, err := service.Import(ctx, ImportInput{
		Name: "renamed", UserPath: "/elsewhere", ImportedFrom: ImportedFromLiteLLM,
		SecretHash: hashSecret(liteLLMToken), Disabled: true,
	})
	require.NoError(t, err)
	assert.False(t, view.Active)
	assert.Equal(t, first.Name, view.Name)
	assert.Equal(t, "/team/k", view.UserPath)
	assert.Equal(t, []string{"gpt-4o"}, view.AllowedModels)
	require.NotNil(t, view.ExpiresAt)
	assert.True(t, view.ExpiresAt.Equal(expires), "a disabled import never clears the expiry")
}

func TestServiceImportUpdatesAKeyAnotherInstanceStored(t *testing.T) {
	now := time.Now().UTC()
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	// Another replica imported the key after this one last refreshed.
	store.keys["elsewhere"] = AuthKey{ID: "elsewhere", Name: "elsewhere", SecretHash: hashSecret(liteLLMToken), ImportedFrom: ImportedFromLiteLLM, Enabled: true, CreatedAt: now, UpdatedAt: now}

	view, outcome, err := service.Import(context.Background(), ImportInput{
		Name:         "again",
		ImportedFrom: ImportedFromLiteLLM,
		SecretHash:   hashSecret(liteLLMToken),
	})
	require.NoError(t, err)
	assert.Equal(t, ImportUpdated, outcome)
	assert.Equal(t, "elsewhere", view.ID)
	assert.Equal(t, "again", view.Name)
}

// A re-import read the key before an administrator narrowed its MCP
// allowlist. Its cache update must not put the broader list back.
func TestServiceImportKeepsAnMCPEditMadeWhileItRan(t *testing.T) {
	ctx := context.Background()
	store := &accessHookStore{testStore: newTestStore(), afterAccess: func() {}}
	service, err := NewService(store)
	require.NoError(t, err)
	first := importLiteLLMKey(t, service, ImportInput{Name: "old", AllowedMCP: []string{"alpha/*"}})

	store.afterImported = func() {
		_, err := service.UpdateAllowedMCP(ctx, first.ID, []string{"alpha/read"})
		require.NoError(t, err)
		// Without a reload from storage the cache keeps what the writes left.
		store.listErr = errors.New("database unavailable")
	}
	view, outcome, err := service.Import(ctx, ImportInput{
		Name: "new", ImportedFrom: ImportedFromLiteLLM, SecretHash: hashSecret(liteLLMToken),
	})
	require.NoError(t, err)
	assert.Equal(t, ImportUpdated, outcome)
	assert.Equal(t, "new", view.Name)

	got, err := service.Authenticate(ctx, liteLLMToken)
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha/read"}, got.AllowedMCP, "the narrowed MCP allowlist is kept")
}

func TestServiceImportNeverTakesOverAKeyFromAnotherSource(t *testing.T) {
	now := time.Now().UTC()
	native := AuthKey{ID: "native", Name: "native", SecretHash: hashSecret(liteLLMToken), Enabled: true, CreatedAt: now, UpdatedAt: now}
	service, err := NewService(newTestStore(native))
	require.NoError(t, err)
	require.NoError(t, service.Refresh(context.Background()))

	_, _, err = service.Import(context.Background(), ImportInput{
		Name:         "again",
		ImportedFrom: ImportedFromLiteLLM,
		SecretHash:   hashSecret(liteLLMToken),
	})
	require.ErrorIs(t, err, ErrSecretHashExists)
	view, err := service.View("native")
	require.NoError(t, err)
	assert.Equal(t, "native", view.Name)
}

func TestServiceImportNormalizesInput(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	view := importLiteLLMKey(t, service, ImportInput{
		SecretHash: " " + strings.ToUpper(hashSecret(liteLLMToken)) + " ",
	})
	assert.Equal(t, "sk-...", view.RedactedValue)

	_, err = service.Authenticate(context.Background(), liteLLMToken)
	require.NoError(t, err)
}

func TestServiceImportValidatesInput(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	valid := ImportInput{
		Name:         "search-team",
		ImportedFrom: ImportedFromLiteLLM,
		SecretHash:   hashSecret(liteLLMToken),
	}
	tests := []struct {
		name   string
		mutate func(*ImportInput)
		want   string
	}{
		{"missing name", func(in *ImportInput) { in.Name = " " }, "name is required"},
		{"unknown source", func(in *ImportInput) { in.ImportedFrom = "bifrost" }, "imported_from"},
		{"missing source", func(in *ImportInput) { in.ImportedFrom = "" }, "imported_from"},
		{"short hash", func(in *ImportInput) { in.SecretHash = "abc123" }, "secret_hash"},
		{"non-hex hash", func(in *ImportInput) { in.SecretHash = strings.Repeat("z", 64) }, "secret_hash"},
		{"token instead of hash", func(in *ImportInput) { in.SecretHash = liteLLMToken }, "secret_hash"},
		{"token as redacted value", func(in *ImportInput) { in.RedactedValue = liteLLMToken }, "redacted_value"},
		{"invalid user path", func(in *ImportInput) { in.UserPath = "/a/../b" }, "user_path"},
		{"expired", func(in *ImportInput) { in.ExpiresAt = &past }, "expires_at"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, err := NewService(newTestStore())
			require.NoError(t, err)
			input := valid
			tt.mutate(&input)

			_, _, err = service.Import(context.Background(), input)
			require.Error(t, err)
			assert.True(t, IsValidationError(err), "error %v is not a validation error", err)
			assert.Contains(t, err.Error(), tt.want)
			assert.Zero(t, service.Total())
		})
	}
}

// The caller authorizes an update against the key as stored, which may be
// one this instance had not loaded when the import began.
func TestServiceImportAsksBeforeUpdatingAKeyAnotherInstanceStored(t *testing.T) {
	now := time.Now().UTC()
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	store.keys["elsewhere"] = AuthKey{ID: "elsewhere", Name: "elsewhere", UserPath: "/team/alpha", DashboardAccess: true, SecretHash: hashSecret(liteLLMToken), ImportedFrom: ImportedFromLiteLLM, Enabled: true, CreatedAt: now, UpdatedAt: now}

	refused := errors.New("refused")
	var asked AuthKey
	_, _, err = service.Import(context.Background(), ImportInput{
		Name:         "again",
		UserPath:     "/",
		ImportedFrom: ImportedFromLiteLLM,
		SecretHash:   hashSecret(liteLLMToken),
		AuthorizeUpdate: func(existing AuthKey) error {
			asked = existing
			return refused
		},
	})
	require.ErrorIs(t, err, refused)
	assert.True(t, asked.DashboardAccess, "asked with the stored key")
	assert.Equal(t, "/team/alpha", store.keys["elsewhere"].UserPath, "the key stays where it was")
}

// Another instance gave the key dashboard access after this one loaded it:
// the update must not go through on the strength of the stale copy.
func TestServiceImportAsksAgainWhenTheStoredAccessChanged(t *testing.T) {
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	first := importLiteLLMKey(t, service, ImportInput{Name: "k", UserPath: "/team/alpha"})
	stored := store.keys[first.ID]
	stored.setAPIAccess([]string{"standard", "admin"})
	store.keys[first.ID] = stored

	refused := errors.New("refused")
	var asked [][]string
	_, _, err = service.Import(context.Background(), ImportInput{
		Name: "k", UserPath: "/",
		ImportedFrom: ImportedFromLiteLLM,
		SecretHash:   hashSecret(liteLLMToken),
		AuthorizeUpdate: func(existing AuthKey) error {
			asked = append(asked, existing.APIAccess)
			if slices.Contains(existing.APIAccess, "admin") {
				return refused
			}
			return nil
		},
	})
	require.ErrorIs(t, err, refused)
	assert.Equal(t, [][]string{{"standard"}, {"standard", "admin"}}, asked, "asked again with the stored access")
	assert.Equal(t, "/team/alpha", store.keys[first.ID].UserPath, "the key stays where it was")
}

func TestServiceAccessFlagWriteAsksAgainAboutAKeyAnotherInstanceMoved(t *testing.T) {
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	first := importLiteLLMKey(t, service, ImportInput{Name: "k", UserPath: "/team/alpha"})
	// Another instance moved the key; this one still caches the old path.
	stored := store.keys[first.ID]
	stored.UserPath = "/"
	store.keys[first.ID] = stored

	var asked []string
	inTeam := func(key AuthKey) error {
		asked = append(asked, key.UserPath)
		if key.UserPath != "/team/alpha" {
			return ErrNotFound
		}
		return nil
	}
	_, err = service.UpdateDashboardAccess(context.Background(), first.ID, true, inTeam)
	require.ErrorIs(t, err, ErrNotFound)
	assert.Equal(t, []string{"/team/alpha", "/"}, asked, "asked again with the stored path")
	assert.False(t, store.keys[first.ID].DashboardAccess, "the moved key keeps its flag")

	// Without a check the write follows the key to where it is stored.
	view, err := service.UpdatePassthroughAccess(context.Background(), first.ID, true, nil)
	require.NoError(t, err)
	assert.True(t, view.PassthroughAccess)
	assert.True(t, store.keys[first.ID].PassthroughAccess)
}

// A key deactivated while its re-import was being stored stays deactivated in
// the cache: the import puts only its own fields there.
func TestServiceImportKeepsADeactivationMadeAlongside(t *testing.T) {
	ctx := context.Background()
	store := &accessHookStore{testStore: newTestStore(), afterAccess: func() {}}
	service, err := NewService(store)
	require.NoError(t, err)
	first := importLiteLLMKey(t, service, ImportInput{Name: "k"})

	store.afterImported = func() {
		require.NoError(t, service.Deactivate(ctx, first.ID))
		// Without a reload from storage the cache keeps what the writes left.
		store.listErr = errors.New("database unavailable")
	}
	view, outcome, err := service.Import(ctx, ImportInput{
		Name: "renamed", ImportedFrom: ImportedFromLiteLLM, SecretHash: hashSecret(liteLLMToken),
	})
	require.NoError(t, err)
	assert.Equal(t, ImportUpdated, outcome)
	assert.Equal(t, "renamed", view.Name)
	assert.False(t, view.Active, "the import does not bring the key back")
	_, err = service.Authenticate(ctx, liteLLMToken)
	require.Error(t, err)
}
