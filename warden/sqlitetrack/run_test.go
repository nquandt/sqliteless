package sqlitetrack

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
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
	"testing"
	"time"

	"github.com/benbjohnson/litestream/file"
	_ "modernc.org/sqlite"

	"github.com/nquandt/sqliteless/warden/lease"
)

// TestMain lets the test binary stand in for warden: the write gate runs
// os.Executable() sqlite-gate <path>.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "test-app" {
		testApp(os.Args[2])
		os.Exit(0)
	}
	if len(os.Args) == 3 && os.Args[1] == "sqlite-gate" {
		if err := HoldGate(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "sqlite-gate:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// testApp is the app in the sidecar tests: one connection, a write for each
// line on stdin ("ok" or the error), until stdin closes.
func testApp(path string) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(200)")
	if err != nil {
		fmt.Println("open:", err)
		return
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		if _, err := db.Exec("INSERT INTO t(v) VALUES ('app')"); err != nil {
			fmt.Println("err:", strings.ReplaceAll(err.Error(), "\n", " "))
		} else {
			fmt.Println("ok")
		}
	}
}

type appProc struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func startApp(t *testing.T, path string) *appProc {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "test-app", path)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	a := &appProc{cmd: cmd, in: in, out: bufio.NewReader(out)}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return a
}

func (a *appProc) write(t *testing.T) string {
	t.Helper()
	if _, err := io.WriteString(a.in, "write\n"); err != nil {
		t.Fatal(err)
	}
	line, err := a.out.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(line)
}

func (a *appProc) stop(t *testing.T) {
	t.Helper()
	_ = a.in.Close()
	if err := a.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

// fakeLease is the blob lease: the test sends the renew loop's event.
type fakeLease struct {
	events   chan lease.Event
	once     sync.Once
	released chan struct{}

	mu      sync.Mutex
	handoff *lease.Handoff
}

func newFakeLease() *fakeLease {
	return &fakeLease{events: make(chan lease.Event, 1), released: make(chan struct{})}
}

func (f *fakeLease) Keep(ctx context.Context, events chan<- lease.Event) {
	select {
	case <-ctx.Done():
	case ev := <-f.events:
		events <- ev
	}
}

func (f *fakeLease) Release(ctx context.Context) error {
	f.once.Do(func() { close(f.released) })
	return nil
}

func (f *fakeLease) WriteHandoff(ctx context.Context, ho lease.Handoff) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handoff = &ho
	return nil
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// runConfig makes a WAL database, the lease ID file init leaves behind, and a
// Config that replicates to a directory and takes its lease from fl.
func runConfig(t *testing.T, fl *fakeLease) Config {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"PRAGMA journal_mode=WAL", "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t(v) VALUES ('a')"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()
	c := Config{
		DBPath:       dbPath,
		Owner:        "test",
		SyncInterval: 100 * time.Millisecond,
		HealthAddr:   freeAddr(t),
		DrainWait:    20 * time.Second,
		Log:          slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		testLease:    func(string) (leaseOps, error) { return fl, nil },
		testReplica:  file.NewReplicaClient(filepath.Join(dir, "replica")),
	}
	if err := os.WriteFile(c.leaseIDPath(), []byte("lease-id"), 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

type health struct {
	code   int
	State  string `json:"state"`
	Writer bool   `json:"writer"`
	Reason string `json:"reason"`
	TXID   string `json:"txid"`
	RTXID  string `json:"replica_txid"`
}

func getHealth(addr string) (health, error) {
	cl := http.Client{Timeout: time.Second}
	resp, err := cl.Get("http://" + addr + "/health")
	if err != nil {
		return health{}, err
	}
	defer resp.Body.Close()
	var h health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return health{}, err
	}
	h.code = resp.StatusCode
	return h, nil
}

// waitHealth polls /health until ok accepts it.
func waitHealth(t *testing.T, addr string, ok func(health) bool) health {
	t.Helper()
	var last health
	var lastErr error
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		h, err := getHealth(addr)
		if err == nil && ok(h) {
			return h
		}
		last, lastErr = h, err
	}
	t.Fatalf("/health never got there: last %+v, %v", last, lastErr)
	return last
}

// waitServing waits until warden serves and Blob (here a directory) has every
// transaction, as after init's priming.
func waitServing(t *testing.T, addr string) health {
	t.Helper()
	return waitHealth(t, addr, func(h health) bool {
		return h.code == http.StatusOK && h.RTXID != "" && h.RTXID != "0000000000000000" && h.RTXID == h.TXID
	})
}

func startRun(ctx context.Context, c Config) <-chan error {
	done := make(chan error, 1)
	go func() { done <- Run(ctx, c) }()
	return done
}

func waitRun(t *testing.T, done <-chan error, within time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		t.Fatalf("Run did not return within %s", within)
		return nil
	}
}

// After a lease-break handover warden is no longer the writer: /health must
// say so (non-200, with the reason), even while it stays up.
func TestHealthNotOKAfterLeaseBreak(t *testing.T) {
	fl := newFakeLease()
	c := runConfig(t, fl)
	c.ExitAfterHandover = false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, c)

	h := waitServing(t, c.HealthAddr)
	if !h.Writer || h.State != "serving" {
		t.Fatalf("serving: %+v", h)
	}

	fl.events <- lease.HandoffRequested
	select {
	case <-fl.released:
	case <-time.After(30 * time.Second):
		t.Fatal("lease not released after the lease break")
	}
	h = waitHealth(t, c.HealthAddr, func(h health) bool { return h.State == "handed-over" })
	if h.code == http.StatusOK || h.Writer {
		t.Fatalf("/health after the handover = %d %+v, want non-200 and writer false", h.code, h)
	}
	if !strings.Contains(h.Reason, "another replica") {
		t.Errorf("reason = %q, want it to say another replica owns the database", h.Reason)
	}
	fl.mu.Lock()
	ho := fl.handoff
	fl.mu.Unlock()
	if ho == nil || !ho.Clean {
		t.Errorf("handoff = %+v, want a clean handoff", ho)
	}

	// Without ExitAfterHandover it waits for the stop signal.
	select {
	case err := <-done:
		t.Fatalf("Run returned before the stop signal: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	if err := waitRun(t, done, 30*time.Second); err != nil {
		t.Fatalf("Run = %v", err)
	}
}

// After a lease-break handover Run returns nil by itself, with no SIGTERM,
// once the server (StopApp) is stopped and the lease released.
func TestRunExitsAfterLeaseBreak(t *testing.T) {
	fl := newFakeLease()
	c := runConfig(t, fl)
	c.ExitAfterHandover = true
	var stopped sync.WaitGroup
	stopped.Add(1)
	var stopOnce sync.Once
	c.StopApp = func() { stopOnce.Do(stopped.Done) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, c)

	waitServing(t, c.HealthAddr)
	fl.events <- lease.HandoffRequested
	if err := waitRun(t, done, 40*time.Second); err != nil {
		t.Fatalf("Run after a lease break = %v, want nil", err)
	}
	select {
	case <-fl.released:
	default:
		t.Error("Run returned without releasing the lease")
	}
	stopped.Wait() // StopApp ran before Run returned (Wait would hang otherwise)
	if _, err := getHealth(c.HealthAddr); err == nil {
		t.Error("/health still answers after Run returned")
	}
}

// Sidecar mode (no StopApp): after the exit the gate keeps the write lock
// while the app still has the database open, and lets go once it closes it.
func TestSidecarGateOutlivesExit(t *testing.T) {
	fl := newFakeLease()
	c := runConfig(t, fl)
	c.ExitAfterHandover = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, c)
	waitServing(t, c.HealthAddr)

	// The app is another process, as in the sidecar mode (POSIX locks are
	// per process: in this one, Litestream's closes would drop its locks).
	app := startApp(t, c.DBPath)
	if got := app.write(t); got != "ok" {
		t.Fatalf("write before the handover: %s", got)
	}

	fl.events <- lease.HandoffRequested
	if err := waitRun(t, done, 40*time.Second); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got := app.write(t); got == "ok" {
		t.Fatal("the app wrote after warden handed over and exited")
	} else if !strings.Contains(got, "SQLITE_BUSY") && !strings.Contains(got, "locked") {
		t.Fatalf("write after the exit: %s, want SQLITE_BUSY", got)
	}
	app.stop(t)

	// The gate child sees the app gone and exits; then the file is writable.
	var lastErr error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		db, err := sql.Open("sqlite", "file:"+c.DBPath+"?_pragma=busy_timeout(0)")
		if err != nil {
			t.Fatal(err)
		}
		_, lastErr = db.Exec("INSERT INTO t(v) VALUES ('later')")
		db.Close()
		if lastErr == nil {
			return
		}
	}
	t.Fatalf("the gate never let go after the app closed the database: %v", lastErr)
}

// A lost lease (no handover possible) also exits, with an error.
func TestRunExitsAfterLeaseLost(t *testing.T) {
	fl := newFakeLease()
	c := runConfig(t, fl)
	c.ExitAfterHandover = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, c)
	waitServing(t, c.HealthAddr)

	fl.events <- lease.Lost
	err := waitRun(t, done, 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "lease lost") {
		t.Fatalf("Run after a lost lease = %v, want a lease lost error", err)
	}
}
