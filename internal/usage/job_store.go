package usage

import (
	"context"
	"errors"
	"time"

	"github.com/goccy/go-json"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

// Leave a claim until expiry so a replayed submission cannot reopen a job.
// The usage row also has a deterministic ID, independent of this short window.
const jobLifetime = 24 * time.Hour

var errJobTrackingDisabled = errors.New("job tracking disabled for Eden AI")

const jobSchema = `CREATE TABLE IF NOT EXISTS usage_jobs (
 id TEXT PRIMARY KEY,
 attribution ` + sqlx.TypeBytes + ` NOT NULL,
 claimed INTEGER NOT NULL DEFAULT 0,
 expires_at ` + sqlx.TypeInt64 + ` NOT NULL
)`

func (s *SQLStore) rememberJob(ctx context.Context, id string, entry *UsageEntry) error {
	if s.jobsDisabled {
		return errJobTrackingDisabled
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO usage_jobs(id, attribution, expires_at) VALUES (?, ?, ?) ON CONFLICT(id) DO NOTHING`, id, data, time.Now().Add(jobLifetime).Unix())
	return err
}

func (s *SQLStore) claimJob(ctx context.Context, id string) (*UsageEntry, error) {
	if s.jobsDisabled {
		return nil, errJobTrackingDisabled
	}
	var data []byte
	err := s.db.QueryRow(ctx, `UPDATE usage_jobs SET claimed = 1 WHERE id = ? AND claimed = 0 AND expires_at > ? RETURNING attribution`, id, time.Now().Unix()).Scan(&data)
	if errors.Is(err, sqlx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entry UsageEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return nil, err
	}
	return &entry, nil
}

func (s *MongoDBStore) rememberJob(ctx context.Context, id string, entry *UsageEntry) error {
	if s.jobs == nil {
		return errJobTrackingDisabled
	}
	_, err := s.jobs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$setOnInsert": bson.M{"attribution": entry, "claimed": false, "expires_at": time.Now().Add(jobLifetime)}}, options.UpdateOne().SetUpsert(true))
	return err
}

func (s *MongoDBStore) claimJob(ctx context.Context, id string) (*UsageEntry, error) {
	if s.jobs == nil {
		return nil, errJobTrackingDisabled
	}
	var job struct {
		Entry UsageEntry `bson:"attribution"`
	}
	err := s.jobs.FindOneAndUpdate(ctx, bson.M{"_id": id, "claimed": false, "expires_at": bson.M{"$gt": time.Now()}}, bson.M{"$set": bson.M{"claimed": true}}).Decode(&job)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &job.Entry, nil
}
