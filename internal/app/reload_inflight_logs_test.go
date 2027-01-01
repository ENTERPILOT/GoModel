package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/usage"
)

// A request that runs past the drain window of a reload finishes after its
// generation closed its loggers. The generation that replaced it must store
// the usage and request log entries of that request, and count its tokens in
// the rate limit windows.
func TestReloadKeepsLogsOfRequestsStillRunning(t *testing.T) {
	const usageJSON = `"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	releaseRequests := sync.OnceFunc(func() { close(release) })
	upstream, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/models": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-4o-mini","object":"model"}]}`)
		},
		"/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			arrived <- struct{}{}
			<-release
			if !strings.Contains(string(body), `"stream":true`) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"late"},"finish_reason":"stop"}],`+usageJSON+`}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"c2","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":"late"},"finish_reason":"stop"}]}`+"\n\n"+
				`data: {"id":"c2","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[],`+usageJSON+"}\n\n"+
				"data: [DONE]\n\n")
		},
	})

	t.Chdir(t.TempDir())
	t.Setenv("STORAGE_TYPE", "sqlite")
	t.Setenv("SQLITE_PATH", filepath.Join(t.TempDir(), "reload.db"))
	t.Setenv("ADMIN_UI_ENABLED", "false")
	t.Setenv("ADMIN_ENDPOINTS_ENABLED", "false")
	t.Setenv("MCP_ENABLED", "false")
	t.Setenv("GOMODEL_OFFLINE", "true")
	t.Setenv("GOMODEL_MASTER_KEY", "")
	t.Setenv("LOGGING_ENABLED", "true")
	t.Setenv("USAGE_ENABLED", "true")
	t.Setenv("RATE_LIMITS_ENABLED", "true")
	t.Setenv("SET_RATE_LIMIT_", "tpm=1000")
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("OPENAI_BASE_URL", upstream.URL)

	ctx := context.Background()
	var storageCfg storage.Config
	newGeneration := func(replaces *App) *App {
		loaded, err := config.Load()
		require.NoError(t, err)
		storageCfg = loaded.Config.Storage.BackendConfig()
		factory := providers.NewProviderFactory()
		factory.Add(openai.Registration)
		application, err := New(ctx, Config{AppConfig: loaded, Factory: factory, Replaces: replaces})
		require.NoError(t, err)
		// A failed test must not leave requests held: the shutdown and the
		// upstream's close both wait for them.
		t.Cleanup(func() {
			releaseRequests()
			_ = application.Shutdown(ctx)
		})
		return application
	}

	first := newGeneration(nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- first.StartWithListener(ctx, listener) }()

	requestIDs := []string{"late-chat", "late-stream"}
	answers := make(chan string, len(requestIDs))
	for i, id := range requestIDs {
		body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]`
		if i == 1 {
			body += `,"stream":true`
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+listener.Addr().String()+"/v1/chat/completions", strings.NewReader(body+"}"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(core.RequestIDHeader, id)
		req.Header.Set(core.UserPathHeader, "/team")
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if !assert.NoError(t, err) {
				answers <- ""
				return
			}
			defer func() { _ = resp.Body.Close() }()
			answer, err := io.ReadAll(resp.Body)
			assert.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode, string(answer))
			answers <- string(answer)
		}()
	}
	for range requestIDs {
		select {
		case <-arrived:
		case <-time.After(30 * time.Second):
			require.FailNow(t, "the requests never reached the provider")
		}
	}

	// The reload: the replacement is built, then the serving generation shuts
	// down. Its drain window ends with both requests still running.
	second := newGeneration(first)
	drain, endDrain := context.WithTimeout(ctx, 50*time.Millisecond)
	defer endDrain()
	require.ErrorIs(t, first.Shutdown(drain), context.DeadlineExceeded)

	releaseRequests()
	for range requestIDs {
		select {
		case answer := <-answers:
			assert.Contains(t, answer, "late", "the client still gets its answer")
		case <-time.After(30 * time.Second):
			require.FailNow(t, "a request never returned its answer")
		}
	}
	require.NoError(t, <-served)

	statuses := second.rateLimits.Service.Statuses(time.Time{})
	require.Len(t, statuses, 1)
	assert.EqualValues(t, 10, statuses[0].TokensUsed, "both requests count in the new token window")

	// Shutting down flushes what the replacement buffered.
	require.NoError(t, second.Shutdown(ctx))
	store, err := storage.New(ctx, storageCfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	usageReader, err := usage.NewReader(store)
	require.NoError(t, err)
	logReader, err := requestlog.NewReader(store)
	require.NoError(t, err)
	for _, id := range requestIDs {
		usageRows, err := usageReader.GetUsageLog(ctx, usage.UsageLogParams{Search: id})
		require.NoError(t, err)
		assert.Len(t, usageRows.Entries, 1, "usage row of %s", id)
		logRows, err := logReader.GetLogs(ctx, requestlog.LogQueryParams{RequestID: id})
		require.NoError(t, err)
		assert.Len(t, logRows.Entries, 1, "request log row of %s", id)
	}
}
