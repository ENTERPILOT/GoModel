package providers

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/storage/mongotest"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

type failingSQLDB struct {
	sqlx.DB
	schemaErr error
	queryErr  error
	execErr   error
}

func (db failingSQLDB) Schema(ctx context.Context, statements ...string) error {
	if db.schemaErr != nil {
		return db.schemaErr
	}
	return db.DB.Schema(ctx, statements...)
}

func (db failingSQLDB) Query(ctx context.Context, query string, args ...any) (sqlx.Rows, error) {
	if db.queryErr != nil {
		return nil, db.queryErr
	}
	return db.DB.Query(ctx, query, args...)
}

func (db failingSQLDB) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	if db.execErr != nil {
		return 0, db.execErr
	}
	return db.DB.Exec(ctx, query, args...)
}

func runSQLCredentialStoreTest(t *testing.T, body func(t *testing.T, store *SQLCredentialStore, db sqlx.DB)) {
	t.Helper()
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		store, err := NewSQLCredentialStore(context.Background(), db)
		require.NoError(t, err)

		body(t, store, db)
	})
}

// runCredentialStoreSuite exercises behaviour every CredentialStore
// implementation owes its callers, against each backend available in this
// environment.
func runCredentialStoreSuite(t *testing.T, body func(t *testing.T, store CredentialStore)) {
	t.Helper()
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		store, err := NewSQLCredentialStore(context.Background(), db)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		body(t, store)
	})
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		store, err := NewMongoDBCredentialStore(db)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		body(t, store)
	})
}

func TestSQLCredentialStoreReopenKeepsRows(t *testing.T) {
	runSQLCredentialStoreTest(t, func(t *testing.T, store *SQLCredentialStore, db sqlx.DB) {
		ctx := context.Background()
		sticky := false
		circuitBreakerEnabled := false
		maxPrice := 0.0
		err := store.Upsert(ctx, ManagedProviderCredential{
			Name:                  "my-openai",
			Type:                  "openai",
			APIKeys:               []string{"sk-one"},
			SessionStickyKeys:     &sticky,
			CircuitBreakerEnabled: &circuitBreakerEnabled,
			ModelFilter:           config.ModelFilter{Include: []string{"*:free"}, Exclude: []string{"*-preview"}, MaxPricePerMtok: &maxPrice},
			Enabled:               true,
		})
		require.NoError(t, err)

		// Reopening against the same database is what every restart does. It
		// must tolerate the already-applied session_sticky_keys migration and
		// keep rows.
		reopened, err := NewSQLCredentialStore(ctx, db)
		require.NoError(t, err)

		got, err := reopened.Get(ctx, "my-openai")
		require.NoError(t, err)
		require.Equal(t, []string{"sk-one"}, got.APIKeys)
		require.NotNil(t, got.SessionStickyKeys)
		require.False(t, *got.SessionStickyKeys)
		require.NotNil(t, got.CircuitBreakerEnabled)
		require.False(t, *got.CircuitBreakerEnabled)
		assert.Equal(t, []string{"*:free"}, got.ModelFilter.Include)
		assert.Equal(t, []string{"*-preview"}, got.ModelFilter.Exclude)
		require.NotNil(t, got.ModelFilter.MaxPricePerMtok)
		assert.Zero(t, *got.ModelFilter.MaxPricePerMtok)
	})
}

func TestCredentialStore_ModelFilterRoundTrip(t *testing.T) {
	runCredentialStoreSuite(t, func(t *testing.T, store CredentialStore) {
		maxPrice := 0.0
		want := config.ModelFilter{
			Include:         []string{"*:free"},
			Exclude:         []string{"*-preview:free"},
			MaxPricePerMtok: &maxPrice,
		}
		require.NoError(t, store.Upsert(context.Background(), ManagedProviderCredential{
			Name: "router", Type: "openai", ModelFilter: want, Enabled: true,
		}))
		got, err := store.Get(context.Background(), "router")
		require.NoError(t, err)
		assert.Equal(t, want.Include, got.ModelFilter.Include)
		assert.Equal(t, want.Exclude, got.ModelFilter.Exclude)
		require.NotNil(t, got.ModelFilter.MaxPricePerMtok)
		assert.Zero(t, *got.ModelFilter.MaxPricePerMtok)
	})
}

func TestSQLCredentialStoreUpsertRejectsInvalidModelFilterPrice(t *testing.T) {
	runSQLCredentialStoreTest(t, func(t *testing.T, store *SQLCredentialStore, _ sqlx.DB) {
		maxPrice := math.NaN()
		err := store.Upsert(context.Background(), ManagedProviderCredential{
			Name:        "router",
			Type:        "openai",
			ModelFilter: config.ModelFilter{MaxPricePerMtok: &maxPrice},
		})
		require.ErrorContains(t, err, "encode provider model filter")
		require.ErrorContains(t, err, "unsupported value: NaN")
	})
}

func TestSQLCredentialStoreGetRejectsInvalidModelFilterJSON(t *testing.T) {
	runSQLCredentialStoreTest(t, func(t *testing.T, store *SQLCredentialStore, db sqlx.DB) {
		ctx := context.Background()
		require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{
			Name: "router",
			Type: "openai",
		}))
		_, err := db.Exec(ctx, `UPDATE provider_credentials SET model_filter = ? WHERE name = ?`, "{invalid", "router")
		require.NoError(t, err)

		_, err = store.Get(ctx, "router")
		require.ErrorContains(t, err, "decode provider model filter")
	})
}

func TestNewSQLCredentialStoreRejectsNilDB(t *testing.T) {
	_, err := NewSQLCredentialStore(context.Background(), nil)
	require.ErrorContains(t, err, "database connection is required")
}

func TestNewSQLCredentialStoreWrapsSchemaAndMigrationErrors(t *testing.T) {
	t.Run("schema", func(t *testing.T) {
		db := failingSQLDB{DB: sqlxtest.NewSQLite(t), schemaErr: errors.New("schema unavailable")}
		_, err := NewSQLCredentialStore(context.Background(), db)
		require.ErrorContains(t, err, "failed to create provider_credentials table")
	})
	t.Run("migration", func(t *testing.T) {
		db := failingSQLDB{DB: sqlxtest.NewSQLite(t), queryErr: errors.New("columns unavailable")}
		_, err := NewSQLCredentialStore(context.Background(), db)
		require.ErrorContains(t, err, "migrate provider_credentials")
	})
}

func TestSQLCredentialStoreOperationErrors(t *testing.T) {
	ctx := context.Background()
	db := sqlxtest.NewSQLite(t)
	_, err := NewSQLCredentialStore(ctx, db)
	require.NoError(t, err)

	queryFailing := &SQLCredentialStore{db: failingSQLDB{DB: db, queryErr: errors.New("query unavailable")}}
	_, err = queryFailing.List(ctx)
	require.ErrorContains(t, err, "list provider credentials")

	execFailing := &SQLCredentialStore{db: failingSQLDB{DB: db, execErr: errors.New("exec unavailable")}}
	err = execFailing.Upsert(ctx, ManagedProviderCredential{Name: "router", Type: "openai"})
	require.ErrorContains(t, err, "upsert provider credential")
	err = execFailing.Delete(ctx, "router")
	require.ErrorContains(t, err, "delete provider credential")
	_, err = execFailing.swapSecrets(ctx, ManagedProviderCredential{Name: "router"}, ManagedProviderCredential{Name: "router"})
	require.ErrorContains(t, err, "swap provider credential secrets")
}

func TestSQLCredentialStoreGetRejectsInvalidJSONColumns(t *testing.T) {
	runSQLCredentialStoreTest(t, func(t *testing.T, store *SQLCredentialStore, db sqlx.DB) {
		ctx := context.Background()
		for _, column := range []string{"api_keys", "api_key_proxy_urls", "models"} {
			name := "router-" + column
			require.NoError(t, store.Upsert(ctx, ManagedProviderCredential{Name: name, Type: "openai"}))
			_, err := db.Exec(ctx, `UPDATE provider_credentials SET `+column+` = ? WHERE name = ?`, "{invalid", name)
			require.NoError(t, err)

			_, err = store.Get(ctx, name)
			require.Error(t, err)
		}
	})
}
