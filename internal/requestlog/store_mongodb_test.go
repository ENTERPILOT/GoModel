package requestlog

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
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

// One entry MongoDB cannot store must not cost the rest of its batch: a NUL
// in a body key is dropped, and an entry that fails the whole insert command
// is retried alone. A batch that stores cleanly takes a single insert.
func TestMongoDBStoreWriteBatchIsolatesUnstorableEntries(t *testing.T) {
	now := time.Date(2026, 1, 16, 12, 0, 0, 0, time.UTC)
	withBody := func(id, body string) *LogEntry {
		return &LogEntry{ID: id, Timestamp: now, Data: &LogData{RequestBody: json.RawMessage(body)}}
	}
	// The server refuses a document nested this deep, failing the command.
	tooDeep := strings.Repeat(`{"a":`, 250) + `1` + strings.Repeat(`}`, 250)

	tests := []struct {
		name        string
		entries     []*LogEntry
		wantFailed  []string
		wantStored  []string
		wantInserts int
	}{
		{
			name:        "clean batch",
			entries:     []*LogEntry{{ID: "a", Timestamp: now}, {ID: "b", Timestamp: now}},
			wantStored:  []string{"a", "b"},
			wantInserts: 1,
		},
		{
			name: "NUL in a body key",
			entries: []*LogEntry{
				{ID: "before", Timestamp: now},
				withBody("nul-key", `{"model":"gpt-4o-mini","metadata":{"a\u0000b":"v"}}`),
				{ID: "after", Timestamp: now},
			},
			wantStored:  []string{"after", "before", "nul-key"},
			wantInserts: 1,
		},
		{
			name: "command-level rejection",
			entries: []*LogEntry{
				{ID: "replayed", Timestamp: now},
				withBody("too-deep", tooDeep),
				{ID: "after", Timestamp: now},
			},
			wantFailed:  []string{"too-deep"},
			wantStored:  []string{"after", "replayed"},
			wantInserts: 1 + 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
				ctx := context.Background()
				store, inserts := newMonitoredMongoDBStore(t, db)
				// Already stored: retrying it alone must count as a replay.
				_, err := store.collection.InsertOne(ctx, &LogEntry{ID: "replayed", Timestamp: now})
				require.NoError(t, err)
				inserts.Store(0)

				err = store.WriteBatch(ctx, tt.entries)

				if tt.wantFailed == nil {
					require.NoError(t, err)
				} else {
					var failed *FailedEntriesError
					require.ErrorAs(t, err, &failed)
					assert.Equal(t, tt.wantFailed, failed.FailedIDs)
					require.ErrorIs(t, err, ErrPartialWrite)
				}
				assert.Equal(t, int64(tt.wantInserts), inserts.Load())
				for _, id := range tt.wantStored {
					count, err := store.collection.CountDocuments(ctx, bson.D{{Key: "_id", Value: id}})
					require.NoError(t, err)
					assert.Equal(t, int64(1), count, "entry %s not stored", id)
				}
			})
		})
	}
}

// Once the write is canceled the per-entry retry stops, and every entry is
// named as not stored.
func TestMongoDBStoreWriteBatchNamesEveryEntryWhenCanceled(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		store, inserts := newMonitoredMongoDBStore(t, db)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		now := time.Date(2026, 1, 16, 12, 0, 0, 0, time.UTC)

		err := store.WriteBatch(ctx, []*LogEntry{{ID: "a", Timestamp: now}, {ID: "b", Timestamp: now}})

		var failed *FailedEntriesError
		require.ErrorAs(t, err, &failed)
		assert.Equal(t, []string{"a", "b"}, failed.FailedIDs)
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, inserts.Load())
	})
}

// newMonitoredMongoDBStore returns a store on db whose insert commands are
// counted.
func newMonitoredMongoDBStore(t *testing.T, db *mongo.Database) (*MongoDBStore, *atomic.Int64) {
	t.Helper()
	store, err := NewMongoDBStore(db, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	inserts := &atomic.Int64{}
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName == "insert" {
			inserts.Add(1)
		}
	}}
	client, err := mongo.Connect(options.Client().ApplyURI(strings.TrimSpace(os.Getenv(mongotest.DSNEnv))).SetMonitor(monitor))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	store.collection = client.Database(db.Name()).Collection(store.collection.Name())
	return store, inserts
}

func TestMongoDBStoreRetentionUpdatesTTLIndexOnRestart(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		readTTL := func(coll *mongo.Collection) (*int32, bool) {
			t.Helper()
			cursor, err := coll.Indexes().List(context.Background())
			require.NoError(t, err)
			var specs []struct {
				Key                bson.D `bson:"key"`
				ExpireAfterSeconds *int32 `bson:"expireAfterSeconds"`
			}
			require.NoError(t, cursor.All(context.Background(), &specs))
			for _, spec := range specs {
				if len(spec.Key) == 1 && spec.Key[0].Key == "timestamp" {
					return spec.ExpireAfterSeconds, true
				}
			}
			return nil, false
		}

		store, err := NewMongoDBStore(db, 30)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		ttl, found := readTTL(store.collection)
		require.True(t, found)
		require.NotNil(t, ttl)
		assert.Equal(t, int32(30*24*60*60), *ttl)

		store2, err := NewMongoDBStore(db, 7)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store2.Close() })
		ttl, found = readTTL(store2.collection)
		require.True(t, found)
		require.NotNil(t, ttl)
		assert.Equal(t, int32(7*24*60*60), *ttl)

		store3, err := NewMongoDBStore(db, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store3.Close() })
		ttl, found = readTTL(store3.collection)
		require.True(t, found)
		assert.Nil(t, ttl)

		store4, err := NewMongoDBStore(db, 14)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store4.Close() })
		ttl, found = readTTL(store4.collection)
		require.True(t, found)
		require.NotNil(t, ttl)
		assert.Equal(t, int32(14*24*60*60), *ttl)
	})
}
