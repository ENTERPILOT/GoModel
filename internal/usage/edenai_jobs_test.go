package usage

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/mongo"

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

func testEdenAIJobClaims(t *testing.T, a, b jobStore) {
	const route = "universal-ai/async"
	complete := func(instance string) *UsageEntry {
		logger := &trackingLogger{enabled: true}
		jobs := EdenAIJobs{store: a}
		submit := jobs.Observer(t.Context(), logger, "POST", route, instance, "ocr/ocr_async/amazon", "req", route)
		require.NotNil(t, submit)
		submit.OnJSONEvent(map[string]any{"public_id": "job"})
		var wg sync.WaitGroup
		replica := EdenAIJobs{store: b}
		for i := range 24 {
			wg.Go(func() {
				target := &jobs
				if i%2 == 0 {
					target = &replica
				}
				poll := target.Observer(t.Context(), logger, "GET", route+"/job", instance, "", "poll", route+"/job")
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
