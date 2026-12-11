package usage

import (
	"context"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

// capturedFieldsLongID does not fit a float64: a store that rounds it reads
// back 1234567890123456800.
const (
	capturedFieldsLongID      = "1234567890123456789"
	capturedFieldsFixtureJSON = `{"app_context":{"session":"s1","step":2,"id":` + capturedFieldsLongID + `,"tags":["a",{"k":null}],"ok":true},"trace":"t-1"}`
)

// capturedFieldsFixture is a nested value as the capture middleware decodes it.
func capturedFieldsFixture() core.CapturedFields {
	return core.CapturedFields{
		"app_context": map[string]any{
			"session": "s1",
			"step":    json.Number("2"),
			"id":      json.Number(capturedFieldsLongID),
			"tags":    []any{"a", map[string]any{"k": nil}},
			"ok":      true,
		},
		"trace": "t-1",
	}
}

// What a request captured is stored as JSON and read back as the same JSON;
// a row without captured fields reads back with none. MongoDB is covered by
// TestMongoDBStoreWriteBatchRoundTripsEveryField.
func TestSQLUsageCapturedFieldsRoundTrip(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		ctx := context.Background()
		store, err := NewSQLStore(ctx, db, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		// PostgreSQL stores the id as a UUID.
		const capturedID, plainID = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
		at := time.Date(2026, 1, 16, 12, 0, 0, 0, time.UTC)
		require.NoError(t, store.WriteBatch(ctx, []*UsageEntry{
			{ID: capturedID, RequestID: "req-captured", Timestamp: at, Model: "gpt-5", Provider: "openai", Endpoint: "/v1/chat/completions", CapturedFields: capturedFieldsFixture()},
			{ID: plainID, RequestID: "req-plain", Timestamp: at.Add(time.Minute), Model: "gpt-5", Provider: "openai", Endpoint: "/v1/chat/completions"},
		}))

		reader, err := NewSQLReader(db)
		require.NoError(t, err)
		result, err := reader.GetUsageLog(ctx, UsageLogParams{})
		require.NoError(t, err)
		require.Len(t, result.Entries, 2)

		byID := make(map[string]UsageLogEntry, len(result.Entries))
		for _, entry := range result.Entries {
			byID[entry.ID] = entry
		}
		captured, err := json.Marshal(byID[capturedID].CapturedFields)
		require.NoError(t, err)
		assert.JSONEq(t, capturedFieldsFixtureJSON, string(captured))
		assert.Contains(t, string(captured), capturedFieldsLongID, "a long id is read back as stored")
		assert.Nil(t, byID[plainID].CapturedFields)
	})
}
