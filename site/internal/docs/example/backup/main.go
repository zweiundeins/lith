// Command backup starts and stops an app whose database Litestream
// replicates to S3, with lith's backup module. It is a module of its own,
// as the backup module is: the site's module never pulls in Litestream.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/zweiundeins/lith/backup"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/writer"
)

func main() {
	start := run
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "verify":
			start = func(string) error { return verify() }
		case "restore":
			start = func(string) error { return restore(os.Args[2:]) }
		}
	}
	if err := start("data/app.db"); err != nil {
		slog.Error("app", "err", err)
		os.Exit(1)
	}
}

// verify is "app verify": one verification run for a systemd timer, so
// that the restore's memory and connections are not the server's. It
// exits non-zero when a replica fails every attempt.
func verify() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := backup.ConfigFromEnv("BACKUP_")
	if err != nil {
		return err
	}
	m, err := backup.New(cfg)
	if err != nil {
		return err
	}
	// Nothing is attached here: name the replicas, or the account list.
	return m.VerifyOnce(ctx, backup.VerifyOptions{
		Names:   func(context.Context) ([]string, error) { return []string{"app"}, nil },
		Retries: []time.Duration{10 * time.Minute},
	})
}

// restore is "app restore <new file> [moment]": it writes the replica's
// latest state, or its state at a moment in RFC 3339, to a new file. With
// BACKUP_AS_OF set it reads the bucket as it was just before that second.
func restore(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: app restore <new file> [moment]")
	}
	var at time.Time // zero: the latest state
	if len(args) > 1 {
		var err error
		if at, err = time.Parse(time.RFC3339, args[1]); err != nil {
			return err
		}
	}
	cfg, err := backup.ConfigFromEnv("BACKUP_")
	if err != nil {
		return err
	}
	m, err := backup.New(cfg)
	if err != nil {
		return err
	}
	return m.RestoreAt(context.Background(), "app", args[0], at)
}

func run(path string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// BACKUP_BUCKET, BACKUP_REGION, BACKUP_ACCESS_KEY_ID and the rest. Without
	// a bucket the manager is disabled and every call below does nothing,
	// so development runs without credentials.
	cfg, err := backup.ConfigFromEnv("BACKUP_")
	if err != nil {
		return err
	}
	m, err := backup.New(cfg)
	if err != nil {
		return err
	}

	// 1. Before the database opens: a fresh disk gets the replica's state.
	if err := m.RestoreIfMissing(ctx, "app", path); err != nil {
		return err
	}
	// 2. Litestream checkpoints at positions it has replicated, and the
	// database keeps its WAL when it closes. Without Litestream the writer
	// checkpoints, or the WAL would grow without end.
	checkpoint := sqlite.CheckpointWriter
	if m.Enabled() {
		checkpoint = sqlite.CheckpointExternal
	}
	db, err := sqlite.Open(ctx, path, sqlite.Options{Checkpoint: checkpoint})
	if err != nil {
		return err
	}
	w, err := writer.New(db, writer.Options{})
	if err != nil {
		return errors.Join(err, db.Close())
	}
	go w.Run(context.Background())
	// 3. Replicate. Attach returns once the first sync reached the replica.
	detach, err := m.Attach(ctx, "app", path)
	if err != nil {
		return errors.Join(err, w.Close(), db.Close())
	}

	jobs, stopJobs := context.WithCancel(context.Background())
	defer stopJobs()
	// Snapshots daily, history pruned after 30 days. An app that attaches its
	// tenants on demand sets Names to its account list here too.
	go m.RunMaintenanceLoop(jobs, backup.MaintenanceOptions{})
	// Verifies daily, and retries a failure after 10 and 30 minutes.
	go m.RunVerifyLoop(jobs, backup.VerifyOptions{
		// An app that attaches its tenants on demand sets Names to its account list.
		OnFail: func(failures []backup.VerifyFailure, span time.Duration) {
			// Once per run, with the replicas that failed every attempt: alert here.
			var names []string
			for _, f := range failures {
				names = append(names, f.Name)
			}
			slog.Error("backup: replicas do not restore", "dbs", names, "first", failures[0].First, "last", failures[0].Last, "span", span)
		},
	})
	prometheus.MustRegister(m.Collector("app")) // app_backup_enabled 0 is the alert for no backup

	srv := &http.Server{Addr: "127.0.0.1:8080", Handler: http.NewServeMux()}
	go srv.ListenAndServe()
	<-ctx.Done()

	// Stop in this order: the requests and the writer, so every accepted
	// write is in the file and no read is open; detach, which starts the
	// WAL over through Litestream and makes the final sync, on a context
	// that is still alive; then the database closes, without a checkpoint
	// of its own.
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(sctx)
	stopJobs()
	err = w.Close()
	err = errors.Join(err, detach(context.Background()))
	return errors.Join(err, db.Close())
}
