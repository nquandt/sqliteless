// Package pgtrack runs one Postgres server with WAL-G to Azure Blob, under the
// same single-writer lease as the SQLite track.
//
//	init: take the lease (breaking it if held), fetch the latest base backup
//	      and set up recovery from the WAL archive. Empty data dir if no backup
//	      exists yet (the postgres entrypoint then runs initdb).
//	run:  keep the lease, take base backups, and on a handoff request or
//	      SIGTERM: make the server read-only, end client sessions, switch WAL,
//	      wait for the archive, record the LSN, release the lease.
//
// Postgres itself archives WAL with archive_command = 'wal-g wal-push %p'.
package pgtrack

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/nquandt/sqliteless/warden/lease"
)

type Config struct {
	PGData      string
	PGConn      string
	ConnString  string
	Container   string
	Prefix      string
	Owner       string
	LeaseTTL    time.Duration
	LeaseRenew  time.Duration
	BackupEvery time.Duration
	HealthAddr  string
	Log         *slog.Logger
}

func (c Config) leaseIDPath() string {
	return filepath.Join(filepath.Dir(c.PGData), ".warden-lease-id")
}

// releasedPath is written by run once the server is fenced and archived and the
// lease released (or once that failed). Wrap waits for it before it stops
// Postgres, so a SIGTERM to the whole replica cannot stop Postgres first.
func (c Config) releasedPath() string {
	return filepath.Join(filepath.Dir(c.PGData), ".warden-released")
}

func (c Config) leaseClient() (*lease.Client, error) {
	return lease.New(c.ConnString, lease.Config{
		Container: c.Container, Blob: c.Prefix + "/lease", Duration: c.LeaseTTL, Renew: c.LeaseRenew,
	}, c.Log)
}

func walg(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "wal-g", args...)
	cmd.Stderr = os.Stderr
	return cmd.Output()
}

func hasBackup(ctx context.Context) (bool, error) {
	out, err := walg(ctx, "backup-list", "--json")
	if err != nil {
		// WAL-G exits non-zero with "No backups found".
		return false, nil
	}
	var list []any
	if json.Unmarshal(out, &list) == nil {
		return len(list) > 0, nil
	}
	return len(strings.TrimSpace(string(out))) > 0, nil
}

// Init is the init container. Runs as root; leaves PGDATA owned by postgres.
func Init(ctx context.Context, c Config) error {
	start := time.Now()
	lc, err := c.leaseClient()
	if err != nil {
		return err
	}
	if err := lc.Ensure(ctx); err != nil {
		return err
	}
	held, err := lc.Acquire(ctx, lease.NewID(), true, 2*c.LeaseTTL+30*time.Second)
	if err != nil {
		return err
	}
	leaseMS := time.Since(start).Milliseconds()
	ho, err := lc.ReadHandoff(ctx)
	if err != nil {
		return err
	}

	if err := os.RemoveAll(c.PGData); err != nil {
		return err
	}
	if err := os.MkdirAll(c.PGData, 0o700); err != nil {
		return err
	}

	ok, err := hasBackup(ctx)
	if err != nil {
		return err
	}
	fetchStart := time.Now()
	if ok {
		if _, err := walg(ctx, "backup-fetch", c.PGData, "LATEST"); err != nil {
			return fmt.Errorf("backup-fetch: %w", err)
		}
		if err := os.WriteFile(filepath.Join(c.PGData, "recovery.signal"), nil, 0o600); err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(c.PGData, "postgresql.auto.conf"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		// Replay every archived segment, then promote onto a new timeline.
		// The new timeline means a stale former owner can never overwrite
		// this owner's WAL in the archive.
		io.WriteString(f, "restore_command = 'wal-g wal-fetch %f %p'\n")
		fmt.Fprintln(f, "recovery_target_timeline = 'latest'")
		fmt.Fprintln(f, "default_transaction_read_only = off")
		f.Close()
	} else if ho != nil && ho.Position != "" {
		return fmt.Errorf("no base backup found, but a handoff at %s exists: refusing to start empty", ho.Position)
	} else {
		// Empty: the postgres entrypoint runs initdb into an empty PGDATA.
		_ = os.Remove(c.PGData)
	}
	fetchMS := time.Since(fetchStart).Milliseconds()

	if err := exec.CommandContext(ctx, "chown", "-R", "postgres:postgres", filepath.Dir(c.PGData)).Run(); err != nil {
		return fmt.Errorf("chown: %w", err)
	}
	_ = os.Remove(c.releasedPath())
	if err := os.WriteFile(c.leaseIDPath(), []byte(held.ID), 0o644); err != nil {
		return err
	}
	c.Log.Info("init done", "restored", ok, "lease_wait_ms", leaseMS, "fetch_ms", fetchMS,
		"total_ms", time.Since(start).Milliseconds(), "handoff", ho)
	return nil
}

func waitReady(ctx context.Context, db *sql.DB) (time.Duration, error) {
	t0 := time.Now()
	for {
		var inRecovery bool
		err := db.QueryRowContext(ctx, "SELECT pg_is_in_recovery()").Scan(&inRecovery)
		if err == nil && !inRecovery {
			return time.Since(t0), nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Run is the sidecar.
func Run(ctx context.Context, c Config) error {
	idb, err := os.ReadFile(c.leaseIDPath())
	if err != nil {
		return fmt.Errorf("no lease from init: %w", err)
	}
	lc, err := c.leaseClient()
	if err != nil {
		return err
	}
	held, err := lc.Adopt(string(idb))
	if err != nil {
		return err
	}
	events := make(chan lease.Event, 1)
	kctx, stopKeep := context.WithCancel(ctx)
	defer stopKeep()
	go held.Keep(kctx, events)

	db, err := sql.Open("pgx", c.PGConn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(2)
	readyIn, err := waitReady(ctx, db)
	if err != nil {
		return err
	}
	c.Log.Info("postgres ready (out of recovery)", "wait_ms", readyIn.Milliseconds())

	if ho, _ := lc.ReadHandoff(ctx); ho != nil && ho.Position != "" {
		var behind bool
		err := db.QueryRowContext(ctx, "SELECT pg_current_wal_lsn() < $1::pg_lsn", ho.Position).Scan(&behind)
		if err != nil {
			c.Log.Warn("check handoff lsn", "err", err)
		} else if behind {
			c.Log.Error("restored server is BEHIND the handoff LSN", "handoff", ho.Position)
		} else {
			c.Log.Info("restored server is at or past the handoff LSN", "handoff", ho.Position)
		}
	}

	var (
		mu    sync.Mutex
		state = "serving"
	)
	setState := func(s string) { mu.Lock(); state = s; mu.Unlock() }
	getState := func() string { mu.Lock(); defer mu.Unlock(); return state }
	if c.HealthAddr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"state": getState(), "owner": c.Owner})
		})
		go http.ListenAndServe(c.HealthAddr, mux)
	}

	backup := func(bctx context.Context, why string) {
		t0 := time.Now()
		cmd := exec.CommandContext(bctx, "wal-g", "backup-push", c.PGData)
		cmd.Stderr = os.Stderr
		cmd.Env = append(os.Environ(), "PGHOST=127.0.0.1", "PGUSER=postgres", "PGPASSWORD=postgres")
		if err := cmd.Run(); err != nil {
			c.Log.Error("base backup", "why", why, "err", err)
			return
		}
		c.Log.Info("base backup done", "why", why, "ms", time.Since(t0).Milliseconds())
	}
	// The first backup is not cancelled by SIGTERM: until it exists, the
	// archive cannot restore this database.
	if ok, _ := hasBackup(ctx); !ok {
		backup(context.WithoutCancel(ctx), "first")
	}
	go func() {
		t := time.NewTicker(c.BackupEvery)
		defer t.Stop()
		for {
			select {
			case <-kctx.Done():
				return
			case <-t.C:
				backup(kctx, "periodic")
			}
		}
	}()

	// handOver always ends with the lease released and the released marker
	// written: a failed fence or archive wait gives a handoff marked not
	// clean, and the next owner recovers from what reached the archive.
	handOver := func(reason string) (err error) {
		t0 := time.Now()
		setState("draining:" + reason)
		cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		var lsn, seg string
		var fenceMS int64
		defer func() {
			if werr := lc.WriteHandoff(cctx, lease.Handoff{Owner: c.Owner, Position: lsn, At: time.Now(), Clean: err == nil}); werr != nil {
				c.Log.Error("write handoff", "err", werr)
			}
			stopKeep()
			if rerr := held.Release(cctx); rerr != nil {
				c.Log.Warn("release", "err", rerr)
			}
			_ = os.WriteFile(c.releasedPath(), []byte(reason), 0o644)
			if err != nil {
				setState("failed")
				c.Log.Error("handed over (not clean)", "reason", reason, "err", err, "total_ms", time.Since(t0).Milliseconds())
				return
			}
			setState("handed-over")
			c.Log.Info("handed over", "reason", reason, "lsn", lsn, "segment", seg,
				"fence_ms", fenceMS, "total_ms", time.Since(t0).Milliseconds())
		}()
		// A handoff must never point at an archive with no base backup.
		if ok, err := hasBackup(cctx); err == nil && !ok {
			backup(cctx, "before handoff")
		}
		if err := fence(cctx, db); err != nil {
			c.Log.Error("fence", "err", err)
		}
		fenceMS = time.Since(t0).Milliseconds()
		// pg_switch_wal returns the end of the switch record, or, when there
		// was nothing to switch, the start of the (empty) current segment. The
		// byte before it is the last one that must reach the archive.
		if err := db.QueryRowContext(cctx, "SELECT l::text, pg_walfile_name(l - 1) FROM pg_switch_wal() AS l").Scan(&lsn, &seg); err != nil {
			return fmt.Errorf("switch wal: %w", err)
		}
		return waitArchived(cctx, db, seg)
	}

	select {
	case ev := <-events:
		switch ev {
		case lease.HandoffRequested:
			if err := handOver("lease-break"); err != nil {
				return err
			}
			<-ctx.Done()
			return nil
		case lease.Lost:
			setState("lost")
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = fence(cctx, db)
			cancel()
			c.Log.Error("lease lost: server fenced read-only")
			<-ctx.Done()
			return errors.New("lease lost")
		}
	case <-ctx.Done():
		return handOver("sigterm")
	}
	return nil
}

// fence makes every new transaction read-only and ends current client sessions.
func fence(ctx context.Context, db *sql.DB) error {
	stmts := []string{
		"ALTER SYSTEM SET default_transaction_read_only = on",
		"SELECT pg_reload_conf()",
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		  WHERE pid <> pg_backend_pid() AND backend_type = 'client backend'`,
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("%s: %w", strings.Fields(s)[0], err)
		}
	}
	return nil
}

func waitArchived(ctx context.Context, db *sql.DB, seg string) error {
	for {
		var last sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT last_archived_wal FROM pg_stat_archiver").Scan(&last); err != nil {
			return err
		}
		// WAL file names sort by timeline, then position.
		if last.Valid && last.String >= seg {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("segment %s not archived: %w", seg, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Wrap runs Postgres (args, e.g. the image's entrypoint and "postgres ...") as
// a child and stands in for it as the container's main process. On SIGTERM or
// SIGINT it waits for run's released marker, up to wait, and only then asks
// Postgres for a fast shutdown. Postgres keeps serving the sidecar's fence,
// WAL switch and archive wait while the replica is stopping.
func Wrap(c Config, wait time.Duration, args []string) error {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // signals reach only us
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case sig := <-sigs:
		t0 := time.Now()
		c.Log.Info("stop requested; waiting for the sidecar to hand over", "signal", sig.String())
		for time.Since(t0) < wait {
			if _, err := os.Stat(c.releasedPath()); err == nil {
				break
			}
			select {
			case err := <-done:
				return err
			case <-time.After(100 * time.Millisecond):
			}
		}
		_, err := os.Stat(c.releasedPath())
		c.Log.Info("stopping postgres", "released", err == nil, "waited_ms", time.Since(t0).Milliseconds())
		_ = cmd.Process.Signal(syscall.SIGINT)
		return <-done
	}
}
