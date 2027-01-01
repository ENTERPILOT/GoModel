//go:build unix

package googlecommon

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFindCredentialsRefusesServiceAccountFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "sa.fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})

	done := make(chan error, 1)
	go func() {
		_, err := FindCredentials(t.Context(), Config{
			AuthType:           "gcp_service_account",
			ServiceAccountFile: fifo,
		})
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "read service account file")
		require.ErrorContains(t, err, "not a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("FindCredentials blocked on a FIFO service_account_file")
	}
}
