package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	mongoIndexNotFoundCode     = 27
	mongoNamespaceNotFoundCode = 26
	mongoSecondsPerDay         = 24 * 60 * 60
)

type mongoIndexSpec struct {
	Name                    string `bson:"name"`
	Key                     bson.D `bson:"key"`
	ExpireAfterSeconds      *int32 `bson:"expireAfterSeconds"`
	PartialFilterExpression bson.D `bson:"partialFilterExpression"`
	Collation               bson.D `bson:"collation"`
	Unique                  bool   `bson:"unique"`
	Sparse                  bool   `bson:"sparse"`
	Hidden                  bool   `bson:"hidden"`
}

func (s mongoIndexSpec) hasCustomOptions() bool {
	return len(s.PartialFilterExpression) > 0 || len(s.Collation) > 0 || s.Unique || s.Sparse || s.Hidden
}

// EnsureMongoTimestampIndex ensures collection has a single-field index on
// timestamp matching retentionDays:
//   - When retentionDays > 0, the index carries expireAfterSeconds = retentionDays * 86400.
//   - When retentionDays <= 0, the index carries no TTL.
//
// Unlike CreateMany (which fails with IndexOptionsConflict when retentionDays
// changes), this reconciles an existing timestamp index in place:
//   - TTL -> different TTL: updates expireAfterSeconds online via collMod.
//   - Non-TTL <-> TTL: drops the existing timestamp index and recreates it.
func EnsureMongoTimestampIndex(ctx context.Context, coll *mongo.Collection, retentionDays int) error {
	if coll == nil {
		return fmt.Errorf("collection is required")
	}

	wantTTL := retentionDays > 0
	var wantSeconds int32
	if wantTTL {
		// expireAfterSeconds is an int32; clamp so a very long retention cannot
		// overflow into a negative TTL.
		wantSeconds = int32(min(retentionDays, math.MaxInt32/mongoSecondsPerDay) * mongoSecondsPerDay)
	}

	existing, found, err := findMongoTimestampIndex(ctx, coll)
	if err != nil {
		return fmt.Errorf("list %s indexes: %w", coll.Name(), err)
	}

	if !found {
		return createMongoTimestampIndex(ctx, coll, wantTTL, wantSeconds)
	}

	hasTTL := existing.ExpireAfterSeconds != nil
	switch {
	case !wantTTL && !hasTTL:
		return nil
	case wantTTL && hasTTL && *existing.ExpireAfterSeconds == wantSeconds:
		return nil
	case wantTTL && hasTTL:
		// Both existing and desired carry a TTL; update online via collMod.
		cmd := bson.D{
			{Key: "collMod", Value: coll.Name()},
			{Key: "index", Value: bson.D{
				{Key: "keyPattern", Value: existing.Key},
				{Key: "expireAfterSeconds", Value: wantSeconds},
			}},
		}
		if err := coll.Database().RunCommand(ctx, cmd).Err(); err != nil {
			return fmt.Errorf("update %s TTL index via collMod: %w", coll.Name(), err)
		}
		slog.Info("updated MongoDB retention TTL index",
			"collection", coll.Name(),
			"old_ttl_seconds", *existing.ExpireAfterSeconds,
			"new_ttl_seconds", wantSeconds)
		return nil
	default:
		// Switching between TTL and non-TTL requires dropping and recreating
		// the timestamp index because collMod cannot add or remove TTL mode.
		// Never drop an operator-customized index (e.g. partialFilterExpression,
		// unique, sparse, collation): recreating it without those options could
		// strip operator guarantees or expand which documents expire.
		if existing.hasCustomOptions() {
			slog.Warn("skipping MongoDB timestamp index recreation to preserve custom index options; update the index manually if you want to toggle retention",
				"collection", coll.Name(),
				"index", existing.Name,
				"retention_days", retentionDays)
			return nil
		}
		if err := coll.Indexes().DropOne(ctx, existing.Name); err != nil && !isMongoCommandErrorCode(err, mongoIndexNotFoundCode) {
			return fmt.Errorf("drop %s timestamp index %q: %w", coll.Name(), existing.Name, err)
		}
		if err := createMongoTimestampIndex(ctx, coll, wantTTL, wantSeconds); err != nil {
			// Best-effort restore of the previous index so the collection is
			// not left without a timestamp/retention index on failure.
			restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if restoreErr := restoreMongoTimestampIndex(restoreCtx, coll, existing); restoreErr != nil {
				return fmt.Errorf("%w (and failed to restore previous index %q: %v)", err, existing.Name, restoreErr)
			}
			return fmt.Errorf("%w (restored previous index %q)", err, existing.Name)
		}
		slog.Info("recreated MongoDB timestamp index for retention change",
			"collection", coll.Name(),
			"retention_days", retentionDays)
		return nil
	}
}

func restoreMongoTimestampIndex(ctx context.Context, coll *mongo.Collection, spec mongoIndexSpec) error {
	model := mongo.IndexModel{
		Keys: spec.Key,
	}
	opts := options.Index()
	if spec.Name != "" {
		opts.SetName(spec.Name)
	}
	if spec.ExpireAfterSeconds != nil {
		opts.SetExpireAfterSeconds(*spec.ExpireAfterSeconds)
	}
	model.Options = opts
	_, err := coll.Indexes().CreateOne(ctx, model)
	return err
}

func findMongoTimestampIndex(ctx context.Context, coll *mongo.Collection) (mongoIndexSpec, bool, error) {
	cursor, err := coll.Indexes().List(ctx)
	if err != nil {
		if isMongoCommandErrorCode(err, mongoNamespaceNotFoundCode) {
			return mongoIndexSpec{}, false, nil
		}
		return mongoIndexSpec{}, false, err
	}
	defer func() { _ = cursor.Close(ctx) }()

	var specs []mongoIndexSpec
	if err := cursor.All(ctx, &specs); err != nil {
		return mongoIndexSpec{}, false, err
	}
	var customMatch mongoIndexSpec
	var hasCustomMatch bool
	for _, spec := range specs {
		if len(spec.Key) == 1 && spec.Key[0].Key == "timestamp" {
			if !spec.hasCustomOptions() {
				return spec, true, nil
			}
			if !hasCustomMatch {
				customMatch = spec
				hasCustomMatch = true
			}
		}
	}
	return customMatch, hasCustomMatch, nil
}

func createMongoTimestampIndex(ctx context.Context, coll *mongo.Collection, wantTTL bool, ttlSeconds int32) error {
	model := mongo.IndexModel{
		Keys: bson.D{{Key: "timestamp", Value: -1}},
	}
	if wantTTL {
		model.Options = options.Index().SetExpireAfterSeconds(ttlSeconds)
	}
	if _, err := coll.Indexes().CreateOne(ctx, model); err != nil {
		return fmt.Errorf("create %s timestamp index: %w", coll.Name(), err)
	}
	return nil
}

func isMongoCommandErrorCode(err error, code int) bool {
	var cmdErr mongo.CommandError
	return errors.As(err, &cmdErr) && cmdErr.HasErrorCode(code)
}
