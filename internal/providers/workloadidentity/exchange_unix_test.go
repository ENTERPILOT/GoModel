//go:build unix

package workloadidentity

import (
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSourceRefusesIdentityTokenFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "token.fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})

	server := newTokenServer(t, func(int) (int, string) { return http.StatusOK, tokenJSON("a", 3600) })
	cfg := anthropicConfig(server.URL)
	cfg.IdentityTokenFile = fifo
	source := newSource(t, cfg, newClock())

	done := make(chan error, 1)
	go func() {
		_, err := source.Token(t.Context())
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "read identity_token_file")
		require.ErrorContains(t, err, "not a regular file")
		assert.Equal(t, 0, server.count())
	case <-time.After(5 * time.Second):
		t.Fatal("Source.Token blocked on a FIFO identity_token_file")
	}
}
