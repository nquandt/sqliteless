// Package sqlitetrack runs one SQLite database file with Litestream to Azure
// Blob, under the single-writer lease.
//
//	init: take the lease (breaking it if held), restore the file, hand the
//	      lease ID to the sidecar through the shared volume.
//	run:  keep the lease, replicate, and own the write gate. On a handoff
//	      request or SIGTERM: close the gate, final sync, record the TXID,
//	      release the lease. After a handoff request (another replica broke
//	      the lease) run then returns by itself (Config.ExitAfterHandover):
//	      the other replica owns the database, and a warden that stays up
//	      with its gate closed only makes the app look healthy while every
//	      write fails.
package sqlitetrack

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/benbjohnson/litestream"
	"github.com/benbjohnson/litestream/abs"
	"github.com/superfly/ltx"
	_ "modernc.org/sqlite"

	"github.com/nquandt/sqliteless/warden/lease"
)

// Config is shared by init and run.
type Config struct {
	DBPath       string // /data/app.db
	Account      string // storage account name
	AccountKey   string // empty: managed identity (Azure's default credential chain)
	Endpoint     string // blob endpoint, https://<account>.blob.core.windows.net/
	ConnString   string // same account with the key, for the lease client; empty with no key
	Container    string
	Prefix       string // db/<project>/<name>
	Owner        string // replica name, for logs and handoff
	LeaseTTL     time.Duration
	LeaseRenew   time.Duration
	SyncInterval time.Duration
	HealthAddr   string        // :7790
	DrainWait    time.Duration // how long to hold the gate for the app to exit

	// StopApp, when set, stops the database server and returns once it has
	// exited. The single-container mode (warden serve) sets it: after the
	// handover the server must go before the gate can let go. In the sidecar
	// mode the platform stops the app container instead.
	StopApp     func()
	L0Retention time.Duration // how long L0 files outlive their compaction into L1 (local disk)

	// The restore history in Blob: a full snapshot every SnapshotInterval,
	// snapshots older than SnapshotRetention deleted (the newest is always
	// kept), and with them every change file before them. 0: Litestream's
	// default (24 h each).
	SnapshotInterval  time.Duration
	SnapshotRetention time.Duration

	Log *slog.Logger

	// Limits, for /status, warnings, and the memory watchdog.
	MaxDBBytes      int64         // the database's size cap (0: none)
	MemoryLimit     int64         // the container's memory limit (0: none known)
	MemoryRestartAt float64       // hand over and exit when memory stays above this share of the limit (0: never)
	MonitorInterval time.Duration // how often the limits are checked (0: 15 s)

	// ExitAfterHandover: after a lease-break handover (another replica broke
	// the lease and now owns the database), and after a lost lease, Run
	// returns at once instead of waiting for a stop signal with the gate
	// closed. A lease-break handover returns nil (exit 0: nothing failed; the
	// platform decides whether to start a replacement), a lost lease an
	// error. The server (StopApp) is stopped first. In the sidecar mode the
	// gate child keeps the write lock until the app has closed the database,
	// so whatever runs the app must stop it when warden exits.
	// WARDEN_EXIT_AFTER_HANDOVER, default true.
	ExitAfterHandover bool

	// Fence, when set, is called the moment a handover starts (and when the
	// lease is lost), before the write gate closes. warden serve uses it to
	// refuse new writes at its gateway at once, instead of letting them wait
	// behind the gate.
	Fence func()

	// Several databases in one process (warden serve with
	// SQLITELESS_DATABASES): one tracker per database.
	//
	// HealthMux, when set, takes this tracker's /health, /status and /ready
	// at HealthPrefix (/<db>/health ...), in place of a listener of its own
	// on HealthAddr.
	HealthMux    *http.ServeMux
	HealthPrefix string
	// OnState, when set, is told each state change (serving, draining:...,
	// handed-over, lost, failed) and its reason.
	OnState func(state, reason string)
	// SharedServer: the server (StopApp) serves other databases too, so a
	// lease-break handover must not stop it. Run then keeps the write gate
	// shut instead: the gate child holds the write lock until the server
	// closes the database (when the process stops), so the server cannot
	// commit a write after the handover position. If the gate did not close,
	// Run returns an error, and the caller must stop the server.
	SharedServer bool

	// Test seams: the lease and the replica, in place of Azure Blob.
	testLease   func(id string) (leaseOps, error)
	testReplica litestream.ReplicaClient
	// For warden import: the lease taken without a break, and the replica
	// at any prefix.
	testAcquire   func(ctx context.Context) (importLease, error)
	testReplicaAt func(prefix string) litestream.ReplicaClient
}

// leaseOps is what Run needs of the lease: *lease.Held and its Client.
type leaseOps interface {
	Keep(ctx context.Context, events chan<- lease.Event)
	Release(ctx context.Context) error
	WriteHandoff(ctx context.Context, ho lease.Handoff) error
}

type azureLease struct {
	*lease.Held
	c *lease.Client
}

func (a azureLease) WriteHandoff(ctx context.Context, ho lease.Handoff) error {
	return a.c.WriteHandoff(ctx, ho)
}

// adoptLease wraps the lease ID that init acquired.
func (c Config) adoptLease(id string) (leaseOps, error) {
	if c.testLease != nil {
		return c.testLease(id)
	}
	lc, err := c.leaseClient()
	if err != nil {
		return nil, err
	}
	held, err := lc.Adopt(id)
	if err != nil {
		return nil, err
	}
	return azureLease{Held: held, c: lc}, nil
}

func (c Config) leaseIDPath() string {
	return filepath.Join(filepath.Dir(c.DBPath), ".warden-lease-id")
}

func (c Config) leaseClient() (*lease.Client, error) {
	lc := lease.Config{
		Container: c.Container,
		Blob:      c.Prefix + "/lease",
		Duration:  c.LeaseTTL,
		Renew:     c.LeaseRenew,
	}
	if c.ConnString == "" {
		return lease.NewWithDefaultCredential(c.Endpoint, lc, c.Log)
	}
	return lease.New(c.ConnString, lc, c.Log)
}

func (c Config) replicaClient() *abs.ReplicaClient { return c.absAt(c.Prefix) }

// replicaAt is the replica of the database at prefix, in the same container.
func (c Config) replicaAt(prefix string) litestream.ReplicaClient { return c.absAt(prefix) }

func (c Config) absAt(prefix string) *abs.ReplicaClient {
	rc := abs.NewReplicaClient()
	rc.AccountName = c.Account
	rc.AccountKey = c.AccountKey
	rc.Endpoint = c.Endpoint
	rc.Bucket = c.Container
	rc.Path = prefix + "/ltx"
	return rc
}

func (c Config) newDB() *litestream.DB {
	db := litestream.NewDB(c.DBPath)
	var rc litestream.ReplicaClient = c.replicaClient()
	if c.testReplica != nil {
		rc = c.testReplica
	}
	db.Replica = litestream.NewReplicaWithClient(db, rc)
	if c.SyncInterval > 0 {
		db.Replica.SyncInterval = c.SyncInterval
	}
	return db
}

// Init takes the lease and restores the database. It is the init container.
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
	leaseAt := time.Since(start)

	ho, err := lc.ReadHandoff(ctx)
	if err != nil {
		return fmt.Errorf("read handoff: %w", err)
	}

	// A fresh replica has an empty volume; clear anything stale anyway, so the
	// file always comes from Blob.
	for _, p := range []string{c.DBPath, c.DBPath + "-wal", c.DBPath + "-shm"} {
		_ = os.Remove(p)
	}
	_ = os.RemoveAll(filepath.Join(filepath.Dir(c.DBPath), "."+filepath.Base(c.DBPath)+"-litestream"))
	if err := os.MkdirAll(filepath.Dir(c.DBPath), 0o755); err != nil {
		return err
	}

	rc := c.replicaClient()
	if err := rc.Init(ctx); err != nil {
		return fmt.Errorf("replica client: %w", err)
	}
	restoreStart := time.Now()
	restoreHow := "parallel"
	if err := os.MkdirAll(filepath.Dir(seedRawPath(c)), 0o755); err != nil {
		return err
	}
	txid, err := fastRestore(ctx, rc, c.DBPath, 8, c.Log, seedRawPath(c))
	if err != nil && !errors.Is(err, litestream.ErrTxNotAvailable) && !errors.Is(err, litestream.ErrNoSnapshots) {
		c.Log.Warn("parallel restore failed; using litestream's restore", "err", err)
		restoreHow = "litestream"
		db := litestream.NewDB(c.DBPath)
		db.Replica = litestream.NewReplicaWithClient(db, rc)
		opt := litestream.NewRestoreOptions()
		opt.OutputPath = c.DBPath
		opt.Parallelism = 8
		txid, err = db.Replica.RestoreWithTXID(ctx, opt)
	}
	restored := true
	switch {
	case err == nil:
	case errors.Is(err, litestream.ErrTxNotAvailable) || errors.Is(err, litestream.ErrNoSnapshots):
		restored = false
		if ho != nil && ho.Position != "" && ho.Position != "0" {
			return fmt.Errorf("no backup found, but a handoff at TXID %s exists: refusing to start empty", ho.Position)
		}
	default:
		return fmt.Errorf("restore: %w", err)
	}
	restoreTook := time.Since(restoreStart)

	if restored && ho != nil && ho.Position != "" {
		want, err := ltx.ParseTXID(ho.Position)
		if err == nil && txid < want {
			return fmt.Errorf("restored TXID %s is behind handoff TXID %s", txid, want)
		}
	}

	// WAL mode for the app and for Litestream.
	sdb, err := sql.Open("sqlite", c.DBPath)
	if err != nil {
		return err
	}
	if _, err := sdb.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
		sdb.Close()
		return err
	}
	sdb.Close()

	// Prime Litestream's local state (its position and L0 file) against the
	// restored file now, before the app can write. Otherwise the sidecar's
	// Litestream starts with no local state, decides the file is "behind the
	// replica", resets its position to the replica's, and skips any WAL
	// frames the app wrote in between: acknowledged writes are lost.
	//
	// Seeding (see seedLitestream) costs one small download. The fallback
	// lets Litestream snapshot the whole file, which it then uploads again.
	primeStart := time.Now()
	prime := "seeded"
	var seedErr error
	if restored {
		seedErr = seedLitestream(ctx, c, rc, txid)
	} else {
		seedErr = errors.New("nothing restored")
	}
	if seedErr != nil {
		prime = "snapshot"
		if restored {
			c.Log.Warn("cannot seed litestream; falling back to a snapshot", "err", seedErr)
		}
		pdb := c.newDB()
		pdb.MonitorInterval = 0
		pdb.Replica.MonitorEnabled = false
		pstore := litestream.NewStore([]*litestream.DB{pdb}, litestream.DefaultCompactionLevels)
		pstore.CompactionMonitorEnabled = false
		pstore.L0RetentionCheckInterval = 0
		if err := pstore.Open(ctx); err != nil {
			return fmt.Errorf("prime litestream: %w", err)
		}
		if err := pdb.SyncAndWait(ctx); err != nil {
			return fmt.Errorf("prime litestream sync: %w", err)
		}
		if err := pstore.Close(ctx); err != nil {
			return fmt.Errorf("prime litestream close: %w", err)
		}
	}
	c.Log.Info("litestream primed", "how", prime, "ms", time.Since(primeStart).Milliseconds())

	if err := os.WriteFile(c.leaseIDPath(), []byte(held.ID), 0o600); err != nil {
		return err
	}
	var size int64
	if fi, err := os.Stat(c.DBPath); err == nil {
		size = fi.Size()
	}
	c.Log.Info("init done",
		"restored", restored, "txid", txid.String(), "bytes", size,
		"lease_wait_ms", leaseAt.Milliseconds(), "restore_ms", restoreTook.Milliseconds(), "restore", restoreHow,
		"total_ms", time.Since(start).Milliseconds(), "handoff", ho)
	return nil
}

// gate is a write lock on the database file. While it is closed the app's
// writes wait on SQLITE_BUSY; reads keep working (WAL mode).
//
// The lock is held by a child process (warden sqlite-gate), not by this one.
// POSIX advisory locks belong to the process, and closing *any* descriptor of
// a file drops all of the process's locks on it. Litestream opens and closes
// the database, WAL and -shm files in this process, which would silently
// reopen an in-process gate.
type gate struct {
	mu    sync.Mutex
	path  string
	cmd   *exec.Cmd
	stdin io.WriteCloser
}

func openGate(path string) (*gate, error) { return &gate{path: path}, nil }

func (g *gate) Close(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cmd != nil {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "sqlite-gate", g.path)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err == nil && strings.TrimSpace(line) != "closed" {
			err = fmt.Errorf("gate: %q", line)
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return fmt.Errorf("close gate: %w", err)
		}
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return ctx.Err()
	}
	g.cmd, g.stdin = cmd, stdin
	return nil
}

func (g *gate) IsClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cmd != nil
}

// HoldGate is the child process: take the write lock, report, and hold it.
// When stdin closes (the sidecar is shutting down) it keeps holding the lock
// until no other process has the database open, so an app that is still
// draining requests can never commit after the handoff. Then it exits.
func HoldGate(path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(60000)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	// A probe descriptor kept open for the life of the process: closing a
	// descriptor would drop this process's POSIX locks on the file.
	probe, err := os.Open(path)
	if err != nil {
		return err
	}
	fmt.Println("closed")
	fmt.Fprintf(os.Stderr, "gate: closed at %s\n", time.Now().Format("15:04:05.000"))
	_, _ = io.Copy(io.Discard, os.Stdin)
	t0 := time.Now()
	for othersOpen(probe) {
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "gate: no other process has the database open after %s; exiting\n", time.Since(t0).Round(time.Millisecond))
	return nil
}

// othersOpen reports whether another process holds SQLite's SHARED lock on
// the database file. Every open WAL-mode connection holds it.
func othersOpen(f *os.File) bool {
	const pendingByte = 0x40000000
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: pendingByte + 2, Len: 510}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lk); err != nil {
		return false
	}
	return lk.Type != syscall.F_UNLCK
}

// release asks the gate child to exit once the app is gone, and waits.
func (g *gate) release(timeout time.Duration) {
	g.mu.Lock()
	cmd, stdin := g.cmd, g.stdin
	g.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = stdin.Close()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
	}
}

// detach asks the gate child to exit once the app is gone, and waits up to
// wait for it. Unlike release it never kills the child: if the app still has
// the database open, the child keeps the write lock after this process exits
// (it is not killed with its parent) and exits by itself once the app has
// closed the database. For the sidecar mode, where nothing in this process
// can stop the app: killing the gate there would let the app commit writes
// that nobody replicates.
func (g *gate) detach(wait time.Duration) bool {
	g.mu.Lock()
	cmd, stdin := g.cmd, g.stdin
	g.mu.Unlock()
	if cmd == nil {
		return true
	}
	_ = stdin.Close()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(wait):
		return false
	}
}

// errDBClosed is the monitor's size check once the store is closing.
var errDBClosed = errors.New("database closed")

// startMonitor runs the limits monitor, which reads the database's size
// through Litestream's *sql.DB. stop ends the monitor's goroutine, waits for
// it, and turns any later size check into errDBClosed (the monitor then falls
// back to the file's size). Call stop before the store closes db: Litestream's
// Close sets the DB's *sql.DB to nil, and a check after that would panic. stop
// may be called more than once.
func startMonitor(c Config, db *litestream.DB) (*monitor, func()) {
	var (
		mu     sync.RWMutex
		closed bool
	)
	mon := newMonitor(c)
	mon.size = func() (int64, error) {
		mu.RLock()
		defer mu.RUnlock()
		if closed {
			return 0, errDBClosed
		}
		sdb := db.SQLDB()
		if sdb == nil {
			return 0, errDBClosed
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var n int64
		err := sdb.QueryRowContext(ctx, "SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()").Scan(&n)
		return n, err
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		mon.run(quit)
	}()
	stop := sync.OnceFunc(func() {
		close(quit)
		<-done
		mu.Lock() // waits for a size check in flight
		closed = true
		mu.Unlock()
	})
	return mon, stop
}

// Run keeps the lease and replicates until ctx ends or the lease is broken,
// then hands over. It is the sidecar, or part of warden serve.
func Run(ctx context.Context, c Config) error {
	idb, err := os.ReadFile(c.leaseIDPath())
	if err != nil {
		return fmt.Errorf("no lease from init: %w", err)
	}
	held, err := c.adoptLease(string(idb))
	if err != nil {
		return err
	}

	db := c.newDB()
	store := litestream.NewStore([]*litestream.DB{db}, litestream.DefaultCompactionLevels)
	if c.L0Retention > 0 {
		// NewStore copies it into the DB; set both.
		store.L0Retention, db.L0Retention = c.L0Retention, c.L0Retention
	}
	if c.SnapshotInterval > 0 {
		store.SnapshotInterval = c.SnapshotInterval
	}
	if c.SnapshotRetention > 0 {
		store.SnapshotRetention = c.SnapshotRetention
	}
	if err := store.Open(ctx); err != nil {
		return fmt.Errorf("open litestream: %w", err)
	}

	g, err := openGate(c.DBPath)
	if err != nil {
		return err
	}

	var (
		mu    sync.Mutex
		state = "serving"
		why   string // why this replica is no longer the writer
	)
	setState := func(s, reason string) {
		mu.Lock()
		state, why = s, reason
		mu.Unlock()
		if c.OnState != nil {
			c.OnState(s, reason)
		}
	}
	if c.OnState != nil {
		c.OnState(state, "")
	}
	getState := func() (string, string) { mu.Lock(); defer mu.Unlock(); return state, why }

	mon, stopMon := startMonitor(c, db)
	defer stopMon()

	if c.HealthAddr != "" || c.HealthMux != nil {
		mux, at := http.NewServeMux(), ""
		if c.HealthMux != nil {
			mux, at = c.HealthMux, c.HealthPrefix
		}
		// /health is 200 only while this replica is the writer: it holds the
		// lease, replicates, and the gate is open. From the first step of a
		// handover (or a lost lease) on it is 503, with the reason in the body,
		// so a probe or an app health check never sees a replica that can no
		// longer write as healthy.
		mux.HandleFunc(at+"/health", func(w http.ResponseWriter, r *http.Request) {
			st, reason := getState()
			closed := g.IsClosed()
			writer := st == "serving" && !closed
			pos, _ := db.Pos()
			rpos := db.Replica.Pos()
			body := map[string]any{
				"state": st, "writer": writer, "gate_closed": closed, "txid": pos.TXID.String(),
				"replica_txid": rpos.TXID.String(), "owner": c.Owner,
			}
			w.Header().Set("Content-Type", "application/json")
			if !writer {
				if reason == "" {
					reason = "write gate closed"
				}
				body["reason"] = reason
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			_ = json.NewEncoder(w).Encode(body)
		})
		// /ready is the main container's readiness probe (the containers of a
		// replica share localhost): writes are only accepted while this
		// sidecar holds the lease and replicates. During a handover, after a
		// lost lease, or if the sidecar is down, ingress stops routing here.
		mux.HandleFunc(at+"/status", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(mon.Status())
		})
		mux.HandleFunc(at+"/ready", func(w http.ResponseWriter, r *http.Request) {
			if st, _ := getState(); st != "serving" || g.IsClosed() {
				http.Error(w, st, http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("ok\n"))
		})
		if c.HealthMux == nil { // else the caller serves the mux
			ln, err := net.Listen("tcp", c.HealthAddr)
			if err != nil {
				c.Log.Error("health listener", "addr", c.HealthAddr, "err", err)
			} else {
				srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
				go func() { _ = srv.Serve(ln) }()
				defer srv.Close()
			}
		}
	}

	events := make(chan lease.Event, 1)
	kctx, stopKeep := context.WithCancel(ctx)
	defer stopKeep()
	go held.Keep(kctx, events)

	// handOver fences, syncs, records the position, and releases.
	//
	// The final sync gets the whole drain budget: Store.Close first stops
	// compaction (so a big compaction can't starve the last upload of CPU or
	// bandwidth), then retries the replica sync until the budget runs out. The
	// handover is only recorded if Blob has every transaction; otherwise the
	// lease is kept until it expires, the error is logged, and the writes
	// after the replica's position exist only on this replica's disk.
	handOver := func(reason string) error {
		t0 := time.Now()
		setState("draining:"+reason, "handing over ("+reason+"): the write gate is closing")
		if c.Fence != nil {
			c.Fence()
		}
		budget := c.DrainWait - 5*time.Second
		if budget < 15*time.Second {
			budget = 15 * time.Second
		}
		cctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		if err := g.Close(cctx); err != nil {
			c.Log.Error("gate", "err", err)
		}
		gateMS := time.Since(t0).Milliseconds()
		c.Log.Info("handoff step", "step", "gate-closed", "ms", gateMS)

		if dl, ok := cctx.Deadline(); ok {
			store.SetShutdownSyncTimeout(time.Until(dl))
		}
		// The monitor reads through the DB's *sql.DB, which Close sets to nil:
		// stop it first, or its next check dereferences nil and warden exits 2
		// after a clean handover.
		stopMon()
		closeErr := store.Close(cctx)
		local, _ := db.Pos()
		replicated := db.Replica.Pos()
		c.Log.Info("handoff step", "step", "synced", "txid", local.TXID.String(),
			"replica_txid", replicated.TXID.String(), "ms", time.Since(t0).Milliseconds())
		if replicated.TXID < local.TXID {
			setState("failed", "final sync incomplete: not handed over")
			c.Log.Error("final sync incomplete: not handing over", "err", closeErr,
				"local_txid", local.TXID.String(), "replica_txid", replicated.TXID.String())
			return fmt.Errorf("final sync: blob has %s, local %s: %v", replicated.TXID, local.TXID, closeErr)
		}
		if closeErr != nil {
			c.Log.Warn("close litestream", "err", closeErr)
		}
		if err := held.WriteHandoff(cctx, lease.Handoff{Owner: c.Owner, Position: replicated.TXID.String(), At: time.Now(), Clean: true}); err != nil {
			c.Log.Error("write handoff", "err", err)
		}
		stopKeep()
		if err := held.Release(cctx); err != nil {
			c.Log.Warn("release", "err", err)
		}
		if reason == "lease-break" {
			setState("handed-over", "handed over: another replica broke the lease and owns the database")
		} else {
			setState("handed-over", "handed over ("+reason+")")
		}
		c.Log.Info("handed over", "reason", reason, "txid", replicated.TXID.String(),
			"gate_ms", gateMS, "total_ms", time.Since(t0).Milliseconds())
		return nil
	}

	// release lets the gate go once the server has exited.
	release := func() {
		if c.StopApp != nil {
			c.StopApp()
		}
		g.release(c.DrainWait)
	}
	// exitRelease is release for an exit that no stop signal asked for. With
	// a server of its own (warden serve) that is release. In the sidecar mode
	// the app is not this process's to stop: the gate child keeps the write
	// lock until the app has closed the database, even after this process
	// exits, so the app can never commit a write nobody replicates.
	exitRelease := func() {
		if c.StopApp != nil {
			release()
			return
		}
		if !g.detach(2 * time.Second) {
			c.Log.Warn("another process still has the database open: the gate keeps the write lock until it closes it; stop the app when warden exits")
		}
	}

	select {
	case ev := <-events:
		switch ev {
		case lease.HandoffRequested:
			if err := handOver("lease-break"); err != nil {
				release()
				return err
			}
			if c.SharedServer {
				// The server keeps serving other databases: keep the gate shut
				// for as long as it has this one open.
				if !g.IsClosed() {
					return errors.New("handed over, but the write gate did not close: the server must stop")
				}
				g.detach(100 * time.Millisecond)
				c.Log.Info("handed over after a lease break: the write gate stays shut until the server stops; the other databases keep serving")
				return nil
			}
			if c.ExitAfterHandover {
				// Another replica owns the database now. Staying up with the
				// gate closed would only keep a replica that cannot write
				// looking alive: exit, and let the platform decide whether to
				// start a replacement.
				c.Log.Info("handed over after a lease break: exiting")
				exitRelease()
				return nil
			}
			// Keep serving reads (gate stays closed) until the platform stops us,
			// then hold the gate until the app has exited.
			<-ctx.Done()
			release()
			return nil
		case lease.Lost:
			// Someone else may already be writing: no final sync, stop at once.
			setState("lost", "lease lost: another replica may be writing")
			if c.Fence != nil {
				c.Fence()
			}
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = g.Close(cctx)
			cancel()
			_ = db.Replica.Stop(true)
			c.Log.Error("lease lost: gate closed, replication stopped")
			if c.ExitAfterHandover {
				exitRelease()
				return errors.New("lease lost: gate closed, exiting")
			}
			<-ctx.Done()
			release()
			return errors.New("lease lost")
		}
	case <-ctx.Done():
		err := handOver("sigterm")
		release()
		return err
	case <-mon.pressure:
		// Exiting gracefully now beats being OOM-killed a moment later: the
		// handover keeps every acknowledged write, and the platform restarts
		// the container, which restores and serves again.
		if err := handOver("memory"); err != nil {
			exitRelease()
			return err
		}
		exitRelease()
		return errors.New("memory near the limit: handed over; exiting so the container restarts")
	}
	return nil
}
