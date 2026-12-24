package run

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/enterpilot/gomodel/internal/storage"
)

func TestParseCLI_StorageSubcommand(t *testing.T) {
	opts, err := parseCLI("gomodel", []string{"storage", "vacuum", "--full"}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, []string{"vacuum", "--full"}, opts.StorageArgs)
	assert.Nil(t, opts.SecretsArgs)
}

func TestParseStorageArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    *storageVacuumOptions
		wantErr string
	}{
		{name: "vacuum", args: []string{"vacuum"}, want: &storageVacuumOptions{}},
		{name: "full and force", args: []string{"vacuum", "--full", "--force"}, want: &storageVacuumOptions{Full: true, Force: true}},
		{name: "help", args: []string{"help"}},
		{name: "vacuum help", args: []string{"vacuum", "-h"}},
		{name: "missing action", args: nil, wantErr: "missing action"},
		{name: "unknown action", args: []string{"compact"}, wantErr: `unknown action "compact"`},
		{name: "extra args", args: []string{"vacuum", "now"}, wantErr: "unexpected arguments"},
		{name: "unknown flag", args: []string{"vacuum", "--unknown"}, wantErr: "flag provided but not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseStorageArgs("gomodel", tt.args, io.Discard, io.Discard)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRunStorageVacuumSQLite(t *testing.T) {
	t.Chdir(t.TempDir())
	dbPath := filepath.Join(t.TempDir(), "gomodel.db")

	// Seed a legacy auto_vacuum=NONE SQLite database with reclaimable pages.
	raw, err := sql.Open("sqlite", dbPath+"?_journal=WAL&_pragma=auto_vacuum(NONE)")
	require.NoError(t, err)
	_, err = raw.Exec(`CREATE TABLE request_logs (id TEXT PRIMARY KEY, data TEXT)`)
	require.NoError(t, err)
	blob := strings.Repeat("b", 8192)
	for i := range 100 {
		_, err = raw.Exec(`INSERT INTO request_logs (id, data) VALUES (?, ?)`, i, blob)
		require.NoError(t, err)
	}
	_, err = raw.Exec(`DELETE FROM request_logs WHERE id >= 2`)
	require.NoError(t, err)
	_, err = raw.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	t.Setenv("STORAGE_TYPE", "sqlite")
	t.Setenv("SQLITE_PATH", dbPath)

	var stdout, stderr bytes.Buffer
	err = Run(context.Background(), Options{
		Args:   []string{"storage", "vacuum"},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	require.NoError(t, err, stderr.String())
	assert.Contains(t, stdout.String(), "sqlite (")
	assert.Contains(t, stdout.String(), "auto_vacuum: NONE -> INCREMENTAL")
	assert.Contains(t, stdout.String(), "reclaimed ")

	err = Run(context.Background(), Options{Args: []string{"storage"}, Stdout: io.Discard, Stderr: io.Discard})
	assert.Equal(t, 2, ExitCode(err))
}

func TestWriteVacuumReportMongoDB(t *testing.T) {
	var out bytes.Buffer
	writeVacuumReport(&out, storage.VacuumResult{
		Backend:     storage.TypeMongoDB,
		Mode:        "compact",
		BytesBefore: 4 * 1024 * 1024,
		BytesAfter:  1 * 1024 * 1024,
		Tables: []storage.TableVacuumReport{{
			Table:       "request_logs",
			BytesBefore: 4 * 1024 * 1024,
			BytesAfter:  1 * 1024 * 1024,
		}},
	})
	assert.Contains(t, out.String(), "request_logs: 4.00 MiB -> 1.00 MiB (reclaimed 3.00 MiB")
	assert.Contains(t, out.String(), "total (compact): 4.00 MiB -> 1.00 MiB (reclaimed 3.00 MiB")

	out.Reset()
	writeVacuumReport(&out, storage.VacuumResult{
		Backend:              storage.TypeMongoDB,
		Mode:                 "compact",
		BytesReclaimed:       512 * 1024,
		FootprintUnavailable: true,
		Tables: []storage.TableVacuumReport{{
			Table:                "request_logs",
			BytesReclaimed:       512 * 1024,
			FootprintUnavailable: true,
		}},
	})
	assert.Contains(t, out.String(), "request_logs: footprint unavailable (reclaimed 512.0 KiB")
	assert.Contains(t, out.String(), "total (compact): footprint unavailable (reclaimed 512.0 KiB")
	assert.NotContains(t, out.String(), "-> 0 B")
}
