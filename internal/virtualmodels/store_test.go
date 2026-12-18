package virtualmodels

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/enterpilot/gomodel/internal/requestparams"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStore_RoundTripRedirectAndPolicy(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()

		redirect := VirtualModel{
			Source:          "fast",
			Targets:         []Target{{Provider: "openai", Model: "gpt-4o", ReasoningEffort: "high"}},
			Description:     "primary",
			Slowdown:        new(0.4),
			Timeout:         new(30),
			ReasoningEffort: "medium",
			Params:          requestparams.Set{"chat_template_kwargs": json.RawMessage(`{"enable_thinking":true}`), "stale": nil},
			DefaultParams:   requestparams.Set{"temperature": json.RawMessage(`1`), "stop": json.RawMessage(`["a","b"]`)},
			SessionAffinity: new(false),
			Failover:        new(false),
			ContextWindow:   new(128000),
			MaxOutputTokens: new(16000),
			Enabled:         true,
		}
		policy := VirtualModel{
			Source:                "openai/gpt-4o",
			ProviderName:          "openai",
			Model:                 "gpt-4o",
			UserPaths:             []string{"/team"},
			Slowdown:              new(0.2),
			DefaultParams:         requestparams.Set{"top_k": json.RawMessage(`20`)},
			ResponseHeaderTimeout: new(45),
			Enabled:               true,
		}
		disabledOverride := VirtualModel{
			Source:   "no-slowdown",
			Targets:  []Target{{Provider: "openai", Model: "gpt-4o"}},
			Slowdown: new(0.0),
			Enabled:  true,
		}
		err := store.Upsert(ctx, redirect)
		require.NoError(t, err)
		err = store.Upsert(ctx, policy)
		require.NoError(t, err)
		err = store.Upsert(ctx, disabledOverride)
		require.NoError(t, err)

		got, err := store.List(ctx)
		require.NoError(t, err)
		require.Len(t, got, 3)

		gotRedirect, err := store.Get(ctx, "fast")
		require.NoError(t, err)
		require.True(t, gotRedirect.IsRedirect())
		require.Len(t, gotRedirect.Targets, 1)
		require.Equal(t, "gpt-4o", gotRedirect.Targets[0].Model)
		require.Equal(t, "openai", gotRedirect.Targets[0].Provider)
		assert.Equal(t, "high", gotRedirect.Targets[0].ReasoningEffort)
		require.NotNil(t, gotRedirect.Slowdown)
		require.Equal(t, 0.4, *gotRedirect.Slowdown)
		require.NotNil(t, gotRedirect.Timeout)
		assert.Equal(t, 30, *gotRedirect.Timeout)
		assert.Nil(t, gotRedirect.ResponseHeaderTimeout)
		assert.Equal(t, "medium", gotRedirect.ReasoningEffort)
		require.Len(t, gotRedirect.Params, 2)
		assert.JSONEq(t, `{"enable_thinking":true}`, string(gotRedirect.Params["chat_template_kwargs"]))
		assert.Contains(t, gotRedirect.Params, "stale")
		assert.Nil(t, gotRedirect.Params["stale"], "a null marker survives the round trip")
		require.Len(t, gotRedirect.DefaultParams, 2)
		assert.JSONEq(t, `1`, string(gotRedirect.DefaultParams["temperature"]))
		assert.JSONEq(t, `["a","b"]`, string(gotRedirect.DefaultParams["stop"]))

		require.NotNil(t, gotRedirect.SessionAffinity)
		require.False(t, *gotRedirect.SessionAffinity, "Get(fast).SessionAffinity: want explicit false")
		require.NotNil(t, gotRedirect.Failover)
		require.False(t, *gotRedirect.Failover, "Get(fast).Failover: want explicit false")
		assert.Equal(t, new(128000), gotRedirect.ContextWindow)
		assert.Equal(t, new(16000), gotRedirect.MaxOutputTokens)

		gotPolicy, err := store.Get(ctx, "openai/gpt-4o")
		require.NoError(t, err)
		require.False(t, gotPolicy.IsRedirect())
		require.Len(t, gotPolicy.UserPaths, 1)
		require.Equal(t, "/team", gotPolicy.UserPaths[0])
		require.NotNil(t, gotPolicy.Slowdown)
		require.Equal(t, 0.2, *gotPolicy.Slowdown)
		assert.Nil(t, gotPolicy.Timeout)
		require.NotNil(t, gotPolicy.ResponseHeaderTimeout)
		assert.Equal(t, 45, *gotPolicy.ResponseHeaderTimeout)
		require.Nil(t, gotPolicy.SessionAffinity)
		require.Nil(t, gotPolicy.Failover)
		assert.Nil(t, gotPolicy.ContextWindow)
		assert.Nil(t, gotPolicy.MaxOutputTokens)
		assert.Empty(t, gotPolicy.ReasoningEffort)
		assert.Nil(t, gotPolicy.Params, "an empty set loads as nil")
		assert.JSONEq(t, `20`, string(gotPolicy.DefaultParams["top_k"]))

		gotDisabled, err := store.Get(ctx, "no-slowdown")
		require.NoError(t, err)
		require.NotNil(t, gotDisabled.Slowdown)
		require.Equal(t, float64(0), *gotDisabled.Slowdown)
	})
}

func TestStore_GetMissingAndDelete(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		_, err := store.Get(ctx, "nope")
		require.ErrorIs(t, err, ErrNotFound)
		err = store.Delete(ctx, "nope")
		require.ErrorIs(t, err, ErrNotFound)
		err = store.Upsert(ctx, VirtualModel{Source: "x", Targets: []Target{{Model: "m"}}, Enabled: true})
		require.NoError(t, err)
		err = store.Delete(ctx, "x")
		require.NoError(t, err)
		_, err = store.Get(ctx, "x")
		require.ErrorIs(t, err, ErrNotFound)
	})
}

func TestSQLStore_ListSurfacesUndecodableRow(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		ctx := context.Background()
		store, err := NewSQLStore(ctx, db)
		require.NoError(t, err)
		err = store.Upsert(ctx, VirtualModel{Source: "ok", Targets: []Target{{Model: "openai/gpt-4o"}}, Enabled: true})
		require.NoError(t, err)
		// A row whose targets column is not JSON cannot be scanned; List must
		// report it rather than return a partial list.
		_, err = db.Exec(ctx, `INSERT INTO virtual_models (source, targets, created_at, updated_at) VALUES ('broken', 'not-json', 0, 0)`)
		require.NoError(t, err)
		_, err = store.List(ctx)
		require.ErrorContains(t, err, "decode targets")
	})
}

// A stored timestamp outside the range JSON can represent — a row written while
// the host clock was wrong, or hand-edited — must still list. The admin API
// serializes every row into one response, so a single unencodable column would
// otherwise fail the whole listing with an opaque 500 (issue #881).
func TestSQLStore_ListsRowWithOutOfRangeTimestamp(t *testing.T) {
	ctx := context.Background()
	db := sqlxtest.NewSQLite(t)
	store, err := NewSQLStore(ctx, db)
	require.NoError(t, err)

	t.Cleanup(func() { _ = store.Close() })

	vm := VirtualModel{
		Source:  "fast",
		Targets: []Target{{Provider: "openai", Model: "gpt-4o"}},
		Enabled: true,
	}
	err = store.Upsert(ctx, vm)
	require.NoError(t, err)

	const beyondYear9999 = int64(99999999999999)
	_, err = db.Exec(ctx,
		"UPDATE virtual_models SET created_at = ?, updated_at = ? WHERE source = ?",
		beyondYear9999, beyondYear9999, vm.Source)
	require.NoError(t, err)

	rows, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].CreatedAt.IsZero())
	assert.True(t, rows[0].UpdatedAt.IsZero(), "timestamps = %s / %s, want the zero time", rows[0].CreatedAt, rows[0].UpdatedAt)
	_, err = json.Marshal(rows)
	require.NoError(t, err)
}

// A table created before the token limit columns existed must upgrade in place
// and keep its rows readable.
func TestSQLStore_UpgradesTableWithoutTokenLimitColumns(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		ctx := context.Background()
		err := db.Schema(ctx, `CREATE TABLE virtual_models (
			source TEXT PRIMARY KEY,
			targets TEXT NOT NULL DEFAULT '[]',
			strategy TEXT NOT NULL DEFAULT '',
			strategy_plugin TEXT NOT NULL DEFAULT '',
			strategy_config TEXT NOT NULL DEFAULT '{}',
			session_affinity TEXT NOT NULL DEFAULT '',
			failover TEXT NOT NULL DEFAULT '',
			provider_name TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			user_paths TEXT NOT NULL DEFAULT '[]',
			description TEXT NOT NULL DEFAULT '',
			slowdown DOUBLE PRECISION DEFAULT NULL,
			enabled `+sqlx.TypeBool+` NOT NULL DEFAULT TRUE,
			created_at `+sqlx.TypeInt64+` NOT NULL,
			updated_at `+sqlx.TypeInt64+` NOT NULL
		)`)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `INSERT INTO virtual_models (source, targets, created_at, updated_at) VALUES (?, ?, 0, 0)`,
			"fast", `[{"model":"openai/gpt-4o"}]`)
		require.NoError(t, err)

		store, err := NewSQLStore(ctx, db)
		require.NoError(t, err)

		got, err := store.Get(ctx, "fast")
		require.NoError(t, err)
		assert.Nil(t, got.ContextWindow)
		assert.Nil(t, got.MaxOutputTokens)

		limit := 128000
		got.ContextWindow = &limit
		require.NoError(t, store.Upsert(ctx, *got))
		got, err = store.Get(ctx, "fast")
		require.NoError(t, err)
		assert.Equal(t, &limit, got.ContextWindow)
	})
}
