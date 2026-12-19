package server

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/usage"
)

type jobResponseWriter struct {
	http.ResponseWriter
	beforeWrite func()
}

func (w jobResponseWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w jobResponseWriter) Write(b []byte) (int, error) {
	w.beforeWrite()
	return w.ResponseWriter.Write(b)
}

func TestEdenAIJobChargesSubmitterOnce(t *testing.T) {
	logger := &collectingUsageLogger{config: usage.Config{Enabled: true}}
	db, err := storage.NewSQLite(storage.SQLiteConfig{Path: filepath.Join(t.TempDir(), "jobs.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	tracker, err := usage.New(t.Context(), &config.Config{Usage: config.UsageConfig{Enabled: true}}, db)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tracker.Close() })
	h := &Handler{usageLogger: logger, usageJobs: tracker.UsageJobs}
	const route = "universal-ai/async"
	const submit = `{"public_id":"job","status":"processing","cost":0}`
	const result = `{"public_id":"job","status":"success","cost":"0.015","usage":{"input_tokens":10},"output":"private"}`
	call := func(method, endpoint, instance, body string) {
		path := "/p/" + instance + "/" + endpoint
		var opts []echotest.Option
		if method == http.MethodPost && instance == "alpha" {
			opts = append(opts, echotest.WithResponseWriter(func(w http.ResponseWriter) http.ResponseWriter {
				return jobResponseWriter{w, func() {
					var n int
					require.NoError(t, db.DB().QueryRow("SELECT COUNT(*) FROM usage_jobs").Scan(&n))
					assert.Equal(t, 1, n, "submission must be saved before relaying its ID")
				}}
			}))
		}
		c, rec := echotest.Request(t, method, path, nil, opts...)
		var report *usage.CostReport
		if method == http.MethodGet && (instance == "v2" || strings.Contains(endpoint, "?")) {
			ctx, r := usage.WithCostReport(c.Request().Context(), false)
			report = r
			c.SetRequest(c.Request().WithContext(ctx))
		}
		info := &core.PassthroughRouteInfo{}
		if method == http.MethodPost && instance != "v2" {
			info.Model = "ocr/ocr_async/amazon"
			ctx := core.WithAuthKeyID(c.Request().Context(), "submitter")
			ctx = core.WithEffectiveUserPath(ctx, "/org/ocr")
			ctx = core.WithSessionID(ctx, "submit-session")
			c.SetRequest(c.Request().WithContext(core.WithRequestLabels(ctx, []string{"ocr"})))
		}
		resp := &core.PassthroughResponse{StatusCode: 200, Headers: map[string][]string{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
		require.NoError(t, h.passthrough().proxyPassthroughResponse(c, "edenai", instance, endpoint, info, resp))
		assert.Equal(t, body, rec.Body.String())
		if report != nil {
			cost, ok := report.Cost()
			if instance != "v2" {
				assert.False(t, ok, "a different caller must not receive the submitter's charge")
				return
			}
			require.True(t, ok)
			assert.InDelta(t, 0.0015, cost, 1e-10)
		}
	}
	call("GET", route+"/job", "alpha", result)
	call("POST", route, "alpha", submit)
	call("GET", route+"/job", "beta", result)
	call("GET", route+"/job", "alpha", submit)
	call("GET", route+"/job", "alpha", `{"public_id":"wrong","status":"success","cost":2}`)
	call("GET", route+"/job", "alpha", `{"status":"fail","cost":2}`)
	call("GET", route+"/job", "alpha", `{"status":"success","cost":"NaN"}`)
	call("GET", route+"/job", "alpha", `{"status":"success","cost":-1}`)
	call("GET", route+"/job", "alpha", `{"status":"success","cost":null}`)
	assert.Empty(t, logger.entries)
	call("GET", route+"/job?output_format=compact", "alpha", result)
	call("GET", route+"/job", "alpha", result)
	call("POST", route, "alpha", submit)
	call("GET", route+"/job", "alpha", result)
	require.Len(t, logger.entries, 1)
	e := logger.entries[0]
	assert.Equal(t, "submitter", e.AuthKeyID)
	assert.Equal(t, "submit-session", e.SessionID)
	assert.Equal(t, "/org/ocr", e.UserPath)
	assert.Equal(t, []string{"ocr"}, e.Labels)
	assert.Equal(t, "/p/alpha/"+route, e.Endpoint)
	assert.Equal(t, "alpha", e.ProviderName)
	assert.Equal(t, "job", e.ProviderID)
	assert.Equal(t, "ocr/ocr_async/amazon", e.Model)
	assert.Equal(t, usage.CostSourceEdenAICost, e.CostSource)
	require.NotNil(t, e.TotalCost)
	assert.InDelta(t, 0.015, *e.TotalCost, 1e-10)
	assert.NotContains(t, e.RawData, "output")

	call("POST", "ocr/ocr_async", "v2", `{"public_id":"job"}`)
	call("GET", "ocr/ocr_async/job/", "v2", `{"status":"finished","results":{"amazon":{"final_status":"succeeded","cost":0.0015}}}`)
	require.Len(t, logger.entries, 2)
	assert.NotEqual(t, e.ID, logger.entries[1].ID)
	assert.Equal(t, "ocr/ocr_async/amazon", logger.entries[1].Model)
	require.NotNil(t, logger.entries[1].TotalCost)
	assert.InDelta(t, 0.0015, *logger.entries[1].TotalCost, 1e-10)
}
