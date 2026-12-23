package usage

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/providers/edenai"
	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/storage/mongotest"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

func TestEdenAIJobConcurrentPolls(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		store := newTestSQLStore(t, db)
		testEdenAIJobClaims(t, store, newTestSQLStore(t, db))
	})
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		a, _ := newMongoUsageStore(t, db, 0)
		b, _ := newMongoUsageStore(t, db, 0)
		testEdenAIJobClaims(t, a, b)
	})
}

type checkedJobStore struct {
	jobStore
	t *testing.T
}

func (s checkedJobStore) claimJob(ctx context.Context, id string) (*UsageEntry, error) {
	entry, err := s.jobStore.claimJob(ctx, id)
	assert.NoError(s.t, err)
	return entry, err
}

func testEdenAIJobClaims(t *testing.T, a, b jobStore) {
	const route = "universal-ai/async"
	complete := func(instance string) *UsageEntry {
		logger := &trackingLogger{enabled: true}
		jobs := JobTracker{store: checkedJobStore{a, t}}
		submit := jobs.Observer(t.Context(), logger, edenai.MatchJobRoute("edenai", "POST", route), "edenai", instance, "ocr/ocr_async/amazon", "req", route)
		require.NotNil(t, submit)
		submit.OnJSONEvent(map[string]any{"public_id": "job.1"})
		var wg sync.WaitGroup
		replica := JobTracker{store: checkedJobStore{b, t}}
		for i := range 24 {
			wg.Go(func() {
				target := &jobs
				if i%2 == 0 {
					target = &replica
				}
				poll := target.Observer(t.Context(), logger, edenai.MatchJobRoute("edenai", "GET", route+"/job.1"), "edenai", instance, "", "poll", route+"/job")
				poll.OnJSONEvent(map[string]any{"status": "success", "cost": 0.002})
			})
		}
		wg.Wait()
		entries := logger.getEntries()
		require.Len(t, entries, 1)
		return entries[0]
	}
	first, other := complete("primary"), complete("secondary")
	assert.NotEqual(t, first.ID, other.ID)
	assert.Equal(t, "req", first.RequestID)
	again, err := b.claimJob(t.Context(), first.ID)
	require.NoError(t, err)
	assert.Nil(t, again)
}

func TestEdenAIJobExpiryWithTrackingDisabled(t *testing.T) {
	db, err := storage.NewSQLite(storage.SQLiteConfig{Path: filepath.Join(t.TempDir(), "jobs.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	enabled, err := New(t.Context(), &config.Config{Usage: config.UsageConfig{Enabled: true}}, db)
	require.NoError(t, err)
	require.NoError(t, enabled.Close())
	_, err = db.DB().Exec("INSERT INTO usage_jobs(id, attribution, expires_at) VALUES (?, ?, ?)", "expired", []byte("{}"), 0)
	require.NoError(t, err)
	disabled, err := New(t.Context(), &config.Config{}, db)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disabled.Close() })
	require.Eventually(t, func() bool {
		var n int
		return db.DB().QueryRow("SELECT COUNT(*) FROM usage_jobs").Scan(&n) == nil && n == 0
	}, 3*time.Second, 10*time.Millisecond)
}

type retryJobStore struct {
	jobStore
	attempts int
}

func (s *retryJobStore) rememberJob(ctx context.Context, id string, e *UsageEntry) error {
	s.attempts++
	if s.attempts == 1 {
		return errors.New("temporary database failure")
	}
	return s.jobStore.rememberJob(ctx, id, e)
}

func TestEdenAIJobRetriesAttribution(t *testing.T) {
	store := &retryJobStore{jobStore: newTestSQLStore(t, sqlxtest.NewSQLite(t))}
	jobs := JobTracker{store: store}
	logger := &trackingLogger{enabled: true}
	const route = "universal-ai/async"
	jobs.Observer(t.Context(), logger, edenai.MatchJobRoute("edenai", "POST", route), "edenai", "primary", "ocr/ocr_async/amazon", "req", route).OnJSONEvent(map[string]any{"public_id": "job"})
	require.Equal(t, 2, store.attempts)
	jobs.Observer(t.Context(), logger, edenai.MatchJobRoute("edenai", "GET", route+"/job"), "edenai", "primary", "", "poll", route).OnJSONEvent(map[string]any{"status": "success", "cost": 0.002})
	require.Len(t, logger.getEntries(), 1)
}

func TestEdenAIJobDisabledStorage(t *testing.T) {
	for _, store := range []jobStore{&SQLStore{jobsDisabled: true}, &MongoDBStore{}} {
		require.ErrorIs(t, store.rememberJob(t.Context(), "id", &UsageEntry{}), errJobTrackingDisabled)
		_, err := store.claimJob(t.Context(), "id")
		require.ErrorIs(t, err, errJobTrackingDisabled)
	}
}
