package usage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ErrPartialWrite indicates that a batch write only partially succeeded.
// Use errors.As to extract details about the failure.
var ErrPartialWrite = errors.New("partial write failure")

// PartialWriteError wraps a mongo.BulkWriteException with additional context
// about how many entries failed vs succeeded.
type PartialWriteError struct {
	TotalEntries int
	FailedCount  int
	// FailedIDs names the entries the server rejected. A replayed ID is not
	// among them: the entry is already stored, as the SQL stores treat it.
	FailedIDs []string
	Cause     mongo.BulkWriteException
}

// FailedEntryIDs names the entries that were not stored. It knows them only
// when every failure is a per-document write error; a write concern error
// leaves the fate of the whole batch unknown.
func (e *PartialWriteError) FailedEntryIDs() ([]string, bool) {
	return e.FailedIDs, e.Cause.WriteConcernError == nil
}

func (e *PartialWriteError) Error() string {
	return fmt.Sprintf("partial usage insert: %d of %d entries failed: %v",
		e.FailedCount, e.TotalEntries, e.Cause.Error())
}

func (e *PartialWriteError) Unwrap() error {
	return ErrPartialWrite
}

// Prometheus metric for usage partial write failures
var usagePartialWriteFailures = promauto.NewCounter(
	prometheus.CounterOpts{
		Name: "gomodel_usage_partial_write_failures_total",
		Help: "Total number of partial write failures when inserting usage entries to MongoDB",
	},
)

// MongoDBStore implements UsageStore for MongoDB.
type MongoDBStore struct {
	jobs                        *mongo.Collection
	collection                  *mongo.Collection
	retentionDays               int
	startPricingSession         func() (mongoPricingSession, error)
	recalculatePricingDocuments func(context.Context, bson.D, PricingResolver, Billing) (RecalculatePricingResult, error)
}

// NewMongoDBStore creates a new MongoDB usage store.
// It creates the collection and indexes if they don't exist.
// MongoDB handles TTL-based cleanup automatically via TTL indexes.
func NewMongoDBStore(database *mongo.Database, retentionDays int) (*MongoDBStore, error) {
	if database == nil {
		return nil, fmt.Errorf("database is required")
	}

	collection := database.Collection("usage")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create indexes for common queries
	indexes := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "request_id", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "provider_id", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "model", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "provider", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "provider_name", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "endpoint", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "user_path", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "session_id", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "auth_key_id", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "cache_type", Value: 1}, {Key: "timestamp", Value: 1}},
		},
		// Serves RecentWrites. Sparse, so history written before the write
		// stamp existed stays out of it.
		{
			Keys:    bson.D{{Key: "written_at", Value: 1}},
			Options: options.Index().SetSparse(true),
		},
	}

	// Add timestamp index - use TTL index if retention is configured,
	// otherwise use a regular descending index for query performance.
	// MongoDB doesn't allow multiple indexes on the same field when one is TTL.
	if retentionDays > 0 {
		// expireAfterSeconds is an int32; clamp so a very long retention cannot
		// overflow into a negative TTL.
		const secondsPerDay = 24 * 60 * 60
		ttlSeconds := int32(min(retentionDays, math.MaxInt32/secondsPerDay) * secondsPerDay)
		indexes = append(indexes, mongo.IndexModel{
			Keys:    bson.D{{Key: "timestamp", Value: -1}},
			Options: options.Index().SetExpireAfterSeconds(ttlSeconds),
		})
	} else {
		indexes = append(indexes, mongo.IndexModel{
			Keys: bson.D{{Key: "timestamp", Value: -1}},
		})
	}

	_, err := collection.Indexes().CreateMany(ctx, indexes)
	if err != nil {
		// Log warning but don't fail - indexes may already exist
		slog.Warn("failed to create some MongoDB indexes for usage", "error", err)
	}

	jobs := database.Collection("usage_jobs")
	if _, err := jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "expires_at", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(0),
	}); err != nil {
		slog.Warn("Eden AI job tracking disabled: could not create expiry index", "error", err)
		jobs = nil
	}
	return &MongoDBStore{
		jobs:          jobs,
		collection:    collection,
		retentionDays: retentionDays,
	}, nil
}

// WriteBatch writes multiple usage entries to MongoDB using InsertMany.
func (s *MongoDBStore) WriteBatch(ctx context.Context, entries []*UsageEntry) error {
	if len(entries) == 0 {
		return nil
	}

	// Convert entries to BSON documents
	docs := make([]any, len(entries))
	for i, e := range entries {
		docs[i] = normalizedUsageEntryForStorage(e)
	}

	// Use unordered insert for better performance (continues on errors)
	opts := options.InsertMany().SetOrdered(false)
	_, err := s.collection.InsertMany(ctx, docs, opts)
	if err != nil {
		// Check if it's a bulk write error with some successes. The driver
		// returns the exception by value, so match the value type.
		if bulkErr, ok := errors.AsType[mongo.BulkWriteException](err); ok {
			failedCount := len(bulkErr.WriteErrors)
			// Log for visibility
			slog.Warn("partial usage insert failure",
				"total", len(entries),
				"failed", failedCount,
				"succeeded", len(entries)-failedCount,
			)
			// Increment metric for operators to detect data loss
			usagePartialWriteFailures.Inc()
			// Return distinguishable error so callers know insert was partial
			return &PartialWriteError{
				TotalEntries: len(entries),
				FailedCount:  failedCount,
				FailedIDs:    rejectedEntryIDs(entries, bulkErr.WriteErrors),
				Cause:        bulkErr,
			}
		}
		return fmt.Errorf("failed to insert usage entries: %w", err)
	}

	return nil
}

// rejectedEntryIDs maps the server's write errors back to entry IDs.
func rejectedEntryIDs(entries []*UsageEntry, writeErrors []mongo.BulkWriteError) []string {
	var ids []string
	for _, we := range writeErrors {
		if storage.IsReplayedMongoID(we.WriteError) || we.Index < 0 || we.Index >= len(entries) || entries[we.Index] == nil {
			continue
		}
		ids = append(ids, entries[we.Index].ID)
	}
	return ids
}

// Flush is a no-op for MongoDB as writes are synchronous.
func (s *MongoDBStore) Flush(_ context.Context) error {
	return nil
}

// Close is a no-op for MongoDB as the client is managed by the storage layer.
func (s *MongoDBStore) Close() error {
	return nil
}
