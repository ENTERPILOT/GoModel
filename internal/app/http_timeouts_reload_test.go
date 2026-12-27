package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

// Streams and provider clients started after a rejected reload must use the
// serving generation's timeouts, not the ones the replacement asked for.
func TestNewRestoresHTTPTimeoutsWhenBootstrapFails(t *testing.T) {
	t.Setenv("STORAGE_TYPE", "sqlite")
	t.Setenv("SQLITE_PATH", filepath.Join(t.TempDir(), "timeouts-reload.db"))
	t.Setenv("ADMIN_UI_ENABLED", "false")
	t.Setenv("ADMIN_ENDPOINTS_ENABLED", "false")
	t.Setenv("MCP_ENABLED", "false")
	t.Setenv("HTTP_TIMEOUT", "")
	t.Setenv("HTTP_RESPONSE_HEADER_TIMEOUT", "")
	t.Setenv("HTTP_STREAM_IDLE_TIMEOUT", "")
	loaded, err := config.Load()
	require.NoError(t, err)

	preTest := httpclient.SnapshotSettings()
	t.Cleanup(func() { httpclient.RestoreSettings(preTest) })
	httpclient.SetConfiguredTimeouts(120, 90)
	httpclient.SetConfiguredStreamIdleTimeout(45)

	// The replacement shortens every timeout and then fails a bootstrap phase.
	loaded.Config.HTTP.Timeout = 3
	loaded.Config.HTTP.ResponseHeaderTimeout = 4
	loaded.Config.HTTP.StreamIdleTimeout = 7
	loaded.Config.Storage.Type = "not-a-backend"
	_, err = New(context.Background(), Config{AppConfig: loaded, Factory: providers.NewProviderFactory()})
	require.Error(t, err, "expected bootstrap to fail")

	assert.Equal(t, 120*time.Second, httpclient.DefaultConfig().Timeout)
	assert.Equal(t, 90*time.Second, httpclient.DefaultConfig().ResponseHeaderTimeout)
	assert.Equal(t, 45*time.Second, httpclient.StreamIdleTimeout())
}
