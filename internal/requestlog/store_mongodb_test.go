package requestlog

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/enterpilot/gomodel/internal/storage/mongotest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewMongoDBStoreDropsLegacyExecutionPlanIndex(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		ctx := context.Background()
		coll := db.Collection("request_logs")
		// A collection from before v0.1.17 still carries the pre-rename index.
		_, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "execution_plan_version_id", Value: 1}}})
		require.NoError(t, err)
		_, err = NewMongoDBStore(db, 0)
		require.NoError(t, err)

		cursor, err := coll.Indexes().List(ctx)
		require.NoError(t, err)

		var specs []bson.M
		err = cursor.All(ctx, &specs)
		require.NoError(t, err)

		for _, spec := range specs {
			require.NotEqual(t, legacyExecutionPlanIndex, spec["name"], "legacy index still present after NewMongoDBStore: %v", specs)
		}
		// A second start finds no legacy index; that is not an error either.
		_, err = NewMongoDBStore(db, 0)
		require.NoError(t, err)
	})
}

func TestIsIndexNotFound(t *testing.T) {
	require.True(t, isIndexNotFound(mongo.CommandError{Code: 27, Name: "IndexNotFound"}))
	require.False(t, isIndexNotFound(mongo.CommandError{Code: 26, Name: "NamespaceNotFound"}))
	require.False(t, isIndexNotFound(errors.New("connection reset")))
}

// An unordered insert stores what it can; the error names only the entries
// the server rejected, and a replayed ID counts as stored.
func TestMongoDBStoreWriteBatchNamesRejectedEntries(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		ctx := context.Background()
		store, err := NewMongoDBStore(db, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		require.NoError(t, db.RunCommand(ctx, bson.D{
			{Key: "collMod", Value: "request_logs"},
			{Key: "validator", Value: bson.D{{Key: "_id", Value: bson.D{{Key: "$ne", Value: "rejected"}}}}},
		}).Err())

		// A duplicate on any other unique index is a rejection, not a replay.
		_, err = db.Collection("request_logs").Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "request_id", Value: 1}},
			Options: options.Index().SetName("test_unique_request_id").SetUnique(true).
				SetPartialFilterExpression(bson.D{{Key: "request_id", Value: bson.D{{Key: "$type", Value: "string"}}}}),
		})
		require.NoError(t, err)

		now := time.Date(2026, 1, 16, 12, 0, 0, 0, time.UTC)
		require.NoError(t, store.WriteBatch(ctx, []*LogEntry{
			{ID: "replayed", RequestID: "req-replay", Timestamp: now},
			{ID: "original", RequestID: "req-1", Timestamp: now},
		}))

		// The replay conflicts only on _id, same-request only on request_id.
		err = store.WriteBatch(ctx, []*LogEntry{
			{ID: "replayed", RequestID: "req-replay", Timestamp: now},
			{ID: "rejected", Timestamp: now},
			{ID: "same-request", RequestID: "req-1", Timestamp: now},
			{ID: "stored", Timestamp: now},
		})

		var partial *PartialWriteError
		require.ErrorAs(t, err, &partial)
		assert.Equal(t, 3, partial.FailedCount)
		ids, known := partial.FailedEntryIDs()
		assert.True(t, known)
		assert.Equal(t, []string{"rejected", "same-request"}, ids)
	})
}
