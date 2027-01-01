package run

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/app"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/storage"
)

// storageCommand is the CLI word that selects the storage maintenance subcommands.
const storageCommand = "storage"

func storageUsage(productName string) string {
	return fmt.Sprintf(`Usage:
  %[1]s storage vacuum [--full] [--force]

Compacts the configured storage backend and reclaims disk space freed by
retention cleanup. Reads the same configuration and environment as the gateway
(STORAGE_TYPE, SQLITE_PATH, POSTGRES_URL, config.yaml).

SQLite:
  - Databases created with auto_vacuum=NONE (existing databases from earlier
    releases) are switched to auto_vacuum=INCREMENTAL and compacted via a
    one-time VACUUM, after which hourly incremental vacuums reclaim freed pages
    automatically. Stop the gateway before running a full SQLite VACUUM.
  - Databases already using auto_vacuum=INCREMENTAL drain all remaining
    freelist pages via PRAGMA incremental_vacuum and checkpoint the WAL.

PostgreSQL:
  - Default runs VACUUM (SKIP_LOCKED, ANALYZE) on the retention tables so dead
    heap, TOAST, and index space is returned to PostgreSQL's Free Space Map
    while skipping tables that cannot be locked immediately.
  - With --full, runs VACUUM (FULL, ANALYZE) to rewrite the tables and return
    freed space to the operating system. Holds an ACCESS EXCLUSIVE lock on each
    table while rewriting it; run during a maintenance window.

MongoDB:
  - Runs WiredTiger's compact command on the retention collections
    (request_logs, usage, response_snapshots, conversation_snapshots) to return
    unused extents back to the operating system. Pass --force when running
    against a replica set primary.

Flags:
  --full    Force a full VACUUM rewrite (SQLite: full VACUUM even when already
            INCREMENTAL; PostgreSQL: VACUUM FULL, acquires ACCESS EXCLUSIVE lock)
  --force   SQLite: skip free-disk-space check before full VACUUM;
            MongoDB: pass force: true to compact (required on replica set primaries)
`, productName)
}

type storageVacuumOptions struct {
	Full  bool
	Force bool
}

// parseStorageArgs parses `storage <action> ...`. A nil result with a nil
// error means help was printed.
func parseStorageArgs(productName string, args []string, stdout, stderr io.Writer) (*storageVacuumOptions, error) {
	if len(args) == 0 {
		fmt.Fprint(stderr, storageUsage(productName))
		return nil, errors.New("storage: missing action (vacuum)")
	}
	switch args[0] {
	case "vacuum":
	case "help", "-h", "--help":
		fmt.Fprint(stdout, storageUsage(productName))
		return nil, nil
	default:
		fmt.Fprint(stderr, storageUsage(productName))
		return nil, fmt.Errorf("storage: unknown action %q (vacuum)", args[0])
	}

	var opts storageVacuumOptions
	flags := flag.NewFlagSet(productName+" storage vacuum", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, storageUsage(productName)) }
	flags.BoolVar(&opts.Full, "full", false, "Force a full VACUUM rewrite")
	flags.BoolVar(&opts.Force, "force", false, "Skip SQLite free-disk-space check before full VACUUM")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, nil
		}
		return nil, err
	}
	if flags.NArg() > 0 {
		return nil, fmt.Errorf("storage vacuum: unexpected arguments: %v", flags.Args())
	}
	return &opts, nil
}

func runStorageVacuum(ctx context.Context, opts Options, vacuumOpts storageVacuumOptions) error {
	if opts.Setup != nil {
		if err := opts.Setup(ctx); err != nil {
			return err
		}
	}
	result, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	// As at gateway start: outbound trust first, so extensions setting up
	// and secret references resolving (a vault behind a private CA) use it.
	// It is process-wide, so it is put back for a caller reusing the process.
	defer httpclient.RestoreTLS(httpclient.SnapshotTLS())
	if err := app.ApplyOutboundTLSEarly(ctx, result.Config.HTTP.TLS); err != nil {
		return err
	}
	if err := configHooks(ctx, opts)(result); err != nil {
		return err
	}
	if err := result.ResolveSecrets(ctx); err != nil {
		return fmt.Errorf("failed to resolve secret references: %w", err)
	}

	report, err := storage.Vacuum(ctx, result.Config.Storage.BackendConfig(), storage.VacuumOptions{
		Full:  vacuumOpts.Full,
		Force: vacuumOpts.Force,
	})
	if err != nil {
		return fmt.Errorf("storage vacuum: %w", err)
	}
	writeVacuumReport(opts.Stdout, report)
	return nil
}

func writeVacuumReport(w io.Writer, report storage.VacuumResult) {
	if report.Note != "" {
		fmt.Fprintf(w, "%s: %s\n", report.Backend, report.Note)
		return
	}
	switch report.Backend {
	case storage.TypeSQLite:
		reclaimed := max(report.BytesBefore-report.BytesAfter, 0)
		fmt.Fprintf(w, "sqlite (%s): %s\n", report.Path, report.Mode)
		fmt.Fprintf(w, "auto_vacuum: %s -> %s\n", report.AutoVacuumBefore, report.AutoVacuumAfter)
		fmt.Fprintf(w, "size: %s -> %s (reclaimed %s in %s)\n",
			humanBytes(report.BytesBefore),
			humanBytes(report.BytesAfter),
			humanBytes(reclaimed),
			report.Duration.Round(time.Millisecond),
		)
	case storage.TypePostgreSQL, storage.TypeMongoDB:
		if len(report.Tables) == 0 {
			fmt.Fprintf(w, "%s (%s): no retention tables found\n", report.Backend, report.Mode)
			return
		}
		for _, tbl := range report.Tables {
			reclaimed := tbl.BytesReclaimed
			if reclaimed == 0 {
				reclaimed = max(tbl.BytesBefore-tbl.BytesAfter, 0)
			}
			if tbl.FootprintUnavailable {
				fmt.Fprintf(w, "%s: footprint unavailable (reclaimed %s in %s)\n",
					tbl.Table,
					humanBytes(reclaimed),
					tbl.Duration.Round(time.Millisecond),
				)
				continue
			}
			fmt.Fprintf(w, "%s: %s -> %s (reclaimed %s in %s)\n",
				tbl.Table,
				humanBytes(tbl.BytesBefore),
				humanBytes(tbl.BytesAfter),
				humanBytes(reclaimed),
				tbl.Duration.Round(time.Millisecond),
			)
		}
		totalReclaimed := report.BytesReclaimed
		if totalReclaimed == 0 && !report.FootprintUnavailable {
			totalReclaimed = max(report.BytesBefore-report.BytesAfter, 0)
		}
		if report.FootprintUnavailable {
			fmt.Fprintf(w, "total (%s): footprint unavailable (reclaimed %s in %s)\n",
				report.Mode,
				humanBytes(totalReclaimed),
				report.Duration.Round(time.Millisecond),
			)
			return
		}
		fmt.Fprintf(w, "total (%s): %s -> %s (reclaimed %s in %s)\n",
			report.Mode,
			humanBytes(report.BytesBefore),
			humanBytes(report.BytesAfter),
			humanBytes(totalReclaimed),
			report.Duration.Round(time.Millisecond),
		)
	}
}

func humanBytes(b int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.2f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
