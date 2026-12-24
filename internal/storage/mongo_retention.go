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
	Name               string `bson:"name"`
	Key                bson.D `bson:"key"`
	ExpireAfterSeconds *int32 `bson:"expireAfterSeconds"`
	Raw                bson.D `bson:"-"`
}

// hasCustomOptions reports whether an existing timestamp index carries any
// operator-configured option beyond standard key/name/version/namespace/TTL
// metadata (for example partialFilterExpression, collation, storageEngine,
// unique, sparse, hidden, or future server options).
func (s mongoIndexSpec) hasCustomOptions() bool {
	for _, elem := range s.Raw {
		switch elem.Key {
		case "v", "key", "name", "ns", "expireAfterSeconds", "background":
			continue
		default:
			return true
		}
	}
	return false
}

func isDefaultMongoTimestampIndexName(name string) bool {
	return name == "" || name == "timestamp_-1" || name == "timestamp_1"
}

func decodeMongoIndexSpec(raw bson.D) (mongoIndexSpec, error) {
	data, err := bson.Marshal(raw)
	if err != nil {
		return mongoIndexSpec{}, err
	}
	var spec mongoIndexSpec
	if err := bson.Unmarshal(data, &spec); err != nil {
		return mongoIndexSpec{}, err
	}
	spec.Raw = raw
	return spec, nil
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
		return createMongoTimestampIndex(ctx, coll, "", wantTTL, wantSeconds)
	}

	hasTTL := existing.ExpireAfterSeconds != nil
	switch {
	case !wantTTL && !hasTTL:
		return nil
	case wantTTL && hasTTL && *existing.ExpireAfterSeconds == wantSeconds:
		return nil
	case existing.hasCustomOptions():
		// Never overwrite or drop an operator-customized index (for example
		// partialFilterExpression, storageEngine, collation, unique, sparse, or
		// hidden): updating its TTL could violate operator policy, and
		// recreating it without those options could strip operator guarantees
		// or expand which documents expire.
		slog.Warn("skipping MongoDB timestamp index update to preserve custom index options; update the index manually if you want to change retention",
			"collection", coll.Name(),
			"index", existing.Name,
			"retention_days", retentionDays)
		return nil
	case wantTTL && hasTTL:
		// Both existing and desired carry a TTL; update online via collMod.
		cmd := bson.D{
			{Key: "collMod", Value: coll.Name()},
			{Key: "index", Value: bson.D{
				{Key: "name", Value: existing.Name},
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
		// Preserve any operator-assigned custom index name when recreating it.
		preserveName := ""
		if !isDefaultMongoTimestampIndexName(existing.Name) {
			preserveName = existing.Name
		}
		if err := coll.Indexes().DropOne(ctx, existing.Name); err != nil && !isMongoCommandErrorCode(err, mongoIndexNotFoundCode) {
			after, stillThere, listErr := findMongoTimestampIndex(ctx, coll)
			if listErr != nil || (stillThere && !after.hasCustomOptions()) {
				return fmt.Errorf("drop %s timestamp index %q: %w", coll.Name(), existing.Name, err)
			}
		}
		if err := createMongoTimestampIndex(ctx, coll, preserveName, wantTTL, wantSeconds); err != nil {
			// Best-effort restore of the previous index so the collection is
			// not left without a timestamp/retention index on failure.
			restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if after, foundAfter, listErr := findMongoTimestampIndex(restoreCtx, coll); listErr == nil && foundAfter && !after.hasCustomOptions() {
				return err
			}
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

	var rawSpecs []bson.D
	if err := cursor.All(ctx, &rawSpecs); err != nil {
		return mongoIndexSpec{}, false, err
	}
	var customMatch mongoIndexSpec
	var hasCustomMatch bool
	for _, raw := range rawSpecs {
		spec, err := decodeMongoIndexSpec(raw)
		if err != nil {
			return mongoIndexSpec{}, false, err
		}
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

func createMongoTimestampIndex(ctx context.Context, coll *mongo.Collection, customName string, wantTTL bool, ttlSeconds int32) error {
	model := mongo.IndexModel{
		Keys: bson.D{{Key: "timestamp", Value: -1}},
	}
	if customName != "" || wantTTL {
		opts := options.Index()
		if customName != "" {
			opts.SetName(customName)
		}
		if wantTTL {
			opts.SetExpireAfterSeconds(ttlSeconds)
		}
		model.Options = opts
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
