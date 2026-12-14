package sqlitetrack

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"text/tabwriter"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/superfly/ltx"
)

// RestoreRequest is a point-in-time restore (warden restore). It only reads
// the live prefix: no lease, no writes.
type RestoreRequest struct {
	Output    string    // new local file; must not exist
	TXID      ltx.TXID  // restore up to this TXID (0: not set)
	Timestamp time.Time // or: the last state committed before this time
	ToPrefix  string    // optional: also replicate the copy to this new, empty prefix
}

// Restore writes the database as of r.TXID or r.Timestamp (or the latest
// state, with neither) into r.Output, and optionally replicates that copy to
// a new prefix, from which an instance can start (WARDEN_PREFIX).
func Restore(ctx context.Context, c Config, r RestoreRequest) (ltx.TXID, error) {
	if r.ToPrefix != "" && r.ToPrefix == c.Prefix {
		return 0, fmt.Errorf("--to-prefix %q is the live prefix", r.ToPrefix)
	}
	src := c.replicaAt(c.Prefix)
	if c.testReplica != nil {
		src = c.testReplica
	}
	var dst litestream.ReplicaClient
	if r.ToPrefix != "" {
		dst = c.replicaAt(r.ToPrefix)
		if err := checkEmpty(ctx, dst); err != nil {
			return 0, fmt.Errorf("--to-prefix %q: %w", r.ToPrefix, err)
		}
	}
	txid, err := restoreCopy(ctx, src, r, c.Log)
	if err != nil {
		return 0, err
	}
	if dst != nil {
		if err := pushCopy(ctx, r.Output, dst, c.Log); err != nil {
			return txid, fmt.Errorf("replicate to %q: %w", r.ToPrefix, err)
		}
	}
	return txid, nil
}

// restoreCopy runs Litestream's restore against a target. Litestream refuses
// an existing output path, and retries if compaction or retention on the live
// replica removes a file while the restore reads it.
func restoreCopy(ctx context.Context, rc litestream.ReplicaClient, r RestoreRequest, log *slog.Logger) (ltx.TXID, error) {
	if r.Output == "" {
		return 0, errors.New("output path required")
	}
	if r.TXID != 0 && !r.Timestamp.IsZero() {
		return 0, errors.New("give a TXID or a timestamp, not both")
	}
	for _, p := range []string{r.Output, r.Output + "-wal", r.Output + "-shm"} {
		if _, err := os.Stat(p); err == nil {
			return 0, fmt.Errorf("%s already exists; refusing to overwrite it", p)
		}
	}
	if err := rc.Init(ctx); err != nil {
		return 0, fmt.Errorf("replica client: %w", err)
	}
	db := litestream.NewDB(r.Output)
	if log != nil {
		db.SetLogger(log)
	}
	db.Replica = litestream.NewReplicaWithClient(db, rc)
	opt := litestream.NewRestoreOptions()
	opt.OutputPath = r.Output
	opt.TXID = r.TXID
	opt.Timestamp = r.Timestamp
	opt.Parallelism = 8
	opt.IntegrityCheck = litestream.IntegrityCheckQuick
	return db.Replica.RestoreWithTXID(ctx, opt)
}

// checkEmpty fails if the replica holds any LTX file.
func checkEmpty(ctx context.Context, rc litestream.ReplicaClient) error {
	if err := rc.Init(ctx); err != nil {
		return err
	}
	for level := 0; level <= litestream.SnapshotLevel; level++ {
		itr, err := rc.LTXFiles(ctx, level, 0, false)
		if err != nil {
			return err
		}
		found := itr.Next()
		err = itr.Err()
		itr.Close()
		if err != nil {
			return err
		}
		if found {
			return errors.New("not empty: it already holds a database")
		}
	}
	return nil
}

// pushCopy replicates a local file to an empty replica, as a fresh instance's
// first sync would, then leaves the file as a plain single file (no WAL, no
// Litestream state next to it).
func pushCopy(ctx context.Context, path string, dst litestream.ReplicaClient, log *slog.Logger) error {
	if err := setJournalMode(ctx, path, "WAL"); err != nil {
		return err
	}
	ldb := litestream.NewDB(path)
	ldb.MonitorInterval = 0
	ldb.Replica = litestream.NewReplicaWithClient(ldb, dst)
	ldb.Replica.MonitorEnabled = false
	store := litestream.NewStore([]*litestream.DB{ldb}, litestream.DefaultCompactionLevels)
	store.CompactionMonitorEnabled = false
	store.L0RetentionCheckInterval = 0
	if log != nil {
		store.Logger = log
		ldb.SetLogger(log)
	}
	if err := store.Open(ctx); err != nil {
		return err
	}
	if err := ldb.SyncAndWait(ctx); err != nil {
		store.Close(ctx)
		return err
	}
	if err := store.Close(ctx); err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"-litestream"))
	return setJournalMode(ctx, path, "DELETE")
}

func setJournalMode(ctx context.Context, path, mode string) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, "PRAGMA journal_mode="+mode)
	return err
}

// ListRestorePoints writes what the live replica holds: per level, the
// files and their TXID and time range; the earliest and the latest state a
// restore can produce.
func ListRestorePoints(ctx context.Context, c Config, w io.Writer) error {
	rc := c.replicaAt(c.Prefix)
	if c.testReplica != nil {
		rc = c.testReplica
	}
	if err := rc.Init(ctx); err != nil {
		return fmt.Errorf("replica client: %w", err)
	}
	return listRestorePoints(ctx, rc, w)
}

func listRestorePoints(ctx context.Context, rc litestream.ReplicaClient, w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "level\tfiles\tfirst txid\tlast txid\toldest\tnewest")
	var earliest, latest *ltx.FileInfo
	var snapshots []*ltx.FileInfo
	for level := 0; level <= litestream.SnapshotLevel; level++ {
		itr, err := rc.LTXFiles(ctx, level, 0, true)
		if err != nil {
			return err
		}
		var n int
		var first, last *ltx.FileInfo
		var oldest, newest time.Time
		for itr.Next() {
			info := itr.Item()
			n++
			if first == nil {
				first = info
			}
			last = info
			if oldest.IsZero() || info.CreatedAt.Before(oldest) {
				oldest = info.CreatedAt
			}
			if info.CreatedAt.After(newest) {
				newest = info.CreatedAt
			}
			// A file that starts at TXID 1 is a whole database: the state at its
			// last TXID can be restored. Restores reach back to the oldest one.
			if info.MinTXID == 1 && (earliest == nil || info.MaxTXID < earliest.MaxTXID) {
				earliest = info
			}
			if latest == nil || info.MaxTXID > latest.MaxTXID {
				latest = info
			}
			if level == litestream.SnapshotLevel {
				snapshots = append(snapshots, info)
			}
		}
		err = itr.Err()
		itr.Close()
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		fmt.Fprintf(tw, "L%d\t%d\t%s\t%s\t%s\t%s\n", level, n, first.MinTXID, last.MaxTXID,
			oldest.UTC().Format(time.RFC3339), newest.UTC().Format(time.RFC3339))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, s := range snapshots {
		fmt.Fprintf(w, "snapshot  txid %s  %s\n", s.MaxTXID, s.CreatedAt.UTC().Format(time.RFC3339Nano))
	}
	if latest == nil {
		fmt.Fprintln(w, "no backup")
		return nil
	}
	if earliest != nil {
		fmt.Fprintf(w, "earliest  txid %s  %s\n", earliest.MaxTXID, earliest.CreatedAt.UTC().Format(time.RFC3339Nano))
	}
	fmt.Fprintf(w, "latest    txid %s  %s\n", latest.MaxTXID, latest.CreatedAt.UTC().Format(time.RFC3339Nano))
	return nil
}
