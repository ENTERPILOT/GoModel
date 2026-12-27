package httpclient

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotAndRestoreSettings(t *testing.T) {
	t.Setenv("HTTP_TIMEOUT", "")
	t.Setenv("HTTP_RESPONSE_HEADER_TIMEOUT", "")
	t.Setenv("HTTP_STREAM_IDLE_TIMEOUT", "")
	preTest := SnapshotSettings()
	t.Cleanup(func() { RestoreSettings(preTest) })

	// Serving values: nothing configured except the timeouts.
	require.NoError(t, SetConfiguredTLS(TLSSettings{}))
	SetConfiguredTimeouts(120, 90)
	streamIdleTimeoutConfigured.Store(false)
	SetConfiguredMaxIdleConnsPerHost(0)
	serving := SnapshotSettings()

	require.NoError(t, SetConfiguredTLS(TLSSettings{InsecureSkipVerify: true}))
	SetConfiguredTimeouts(3, 4)
	SetConfiguredStreamIdleTimeout(7)
	SetConfiguredMaxIdleConnsPerHost(1)

	RestoreSettings(serving)

	assert.Nil(t, ConfiguredTLS())
	cfg := DefaultConfig()
	assert.Equal(t, 120*time.Second, cfg.Timeout)
	assert.Equal(t, 90*time.Second, cfg.ResponseHeaderTimeout)
	assert.Equal(t, DefaultMaxIdleConnsPerHost, cfg.MaxIdleConnsPerHost)
	assert.Equal(t, DefaultStreamIdleTimeout, StreamIdleTimeout())
}
