//go:build quicsql

package serve

// The SQLITELESS_* tuning settings (TuningFromEnv), end to end: each test
// writes the config with Config, starts quicSQL in-process on it, and checks
// the limit bites. Run with ./build.sh test ./serve.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"quicsql.net/config"
	"quicsql.net/serverd"
)

// startQuicSQL runs quicSQL on the generated config for a fresh database and
// returns the database's base URL (http://addr/app).
func startQuicSQL(t *testing.T, tu Tuning) string {
	t.Helper()
	dir := t.TempDir()
	db := filepath.Join(dir, "app.db")
	if err := os.WriteFile(db, nil, 0o600); err != nil { // an empty file is an empty database
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	yaml, err := Config(Options{DBName: "app", DBPath: db, Listen: addr, Open: true, Tuning: tu})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "quicsql.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("quicSQL rejects the config: %v\n%s", err, yaml)
	}
	in, err := serverd.Run(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		in.Shutdown(ctx)
	})
	base := "http://" + addr + "/app"
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if r, err := http.Get(base + "/v2"); err == nil {
			r.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("quicSQL did not start")
		}
	}
	return base
}

type hranaResp struct {
	status int
	body   string
	Baton  *string `json:"baton"`
	Result []struct {
		Type     string                   `json:"type"`
		Error    struct{ Message string } `json:"error"`
		Response struct {
			Result struct {
				Rows [][]any `json:"rows"`
			} `json:"result"`
		} `json:"response"`
	} `json:"results"`
}

// pipeline runs sqls as one Hrana v2 pipeline request on the stream baton
// (nil: a new stream).
func pipeline(t *testing.T, base string, baton *string, sqls ...string) hranaResp {
	t.Helper()
	req := map[string]any{"baton": baton}
	var reqs []any
	for _, s := range sqls {
		reqs = append(reqs, map[string]any{"type": "execute", "stmt": map[string]any{"sql": s}})
	}
	req["requests"] = reqs
	body, _ := json.Marshal(req)
	r, err := http.Post(base+"/v2/pipeline", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	out := hranaResp{status: r.StatusCode, body: string(b)}
	if r.StatusCode == http.StatusOK {
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
	}
	return out
}

// mustOK fails unless every statement in the response succeeded.
func mustOK(t *testing.T, r hranaResp) hranaResp {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("status %d: %s", r.status, r.body)
	}
	for _, res := range r.Result {
		if res.Type != "ok" {
			t.Fatalf("statement failed: %s", r.body)
		}
	}
	return r
}

func count(t *testing.T, base string) string {
	t.Helper()
	r := mustOK(t, pipeline(t, base, nil, "SELECT count(*) FROM t"))
	v, _ := r.Result[0].Response.Result.Rows[0][0].(map[string]any) // {"type":"integer","value":"3"}
	s, _ := v["value"].(string)
	return s
}

// slowSQL runs for many seconds unless interrupted.
const slowSQL = "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 2000000000) SELECT count(*) FROM c"

// An open transaction idle past SQLITELESS_TX_IDLE_TIMEOUT is rolled back, and
// the client's next request on it gets a clear error.
func TestTxIdleTimeoutRollsBack(t *testing.T) {
	base := startQuicSQL(t, Tuning{TxIdleTimeout: time.Second})
	mustOK(t, pipeline(t, base, nil, "CREATE TABLE t(x)"))

	r := mustOK(t, pipeline(t, base, nil, "BEGIN", "INSERT INTO t VALUES (1)"))
	time.Sleep(1500 * time.Millisecond)
	r = pipeline(t, base, r.Baton, "COMMIT")
	if r.status != http.StatusBadRequest || !strings.Contains(r.body, "invalid or expired baton") {
		t.Fatalf("COMMIT after idling: want 400 invalid or expired baton, got %d %s", r.status, r.body)
	}
	if n := count(t, base); n != "0" {
		t.Fatalf("rows after the rollback: %s, want 0", n)
	}

	// Within the timeout the transaction commits.
	r = mustOK(t, pipeline(t, base, nil, "BEGIN", "INSERT INTO t VALUES (1)"))
	time.Sleep(300 * time.Millisecond)
	mustOK(t, pipeline(t, base, r.Baton, "COMMIT"))
	if n := count(t, base); n != "1" {
		t.Fatalf("rows after the commit: %s, want 1", n)
	}
}

// A stream (and its transaction) busy past SQLITELESS_MAX_TX_LIFETIME ends, even
// though it was never idle for long.
func TestMaxTxLifetimeEndsStream(t *testing.T) {
	base := startQuicSQL(t, Tuning{MaxTxLifetime: 1500 * time.Millisecond})
	mustOK(t, pipeline(t, base, nil, "CREATE TABLE t(x)"))

	r := mustOK(t, pipeline(t, base, nil, "BEGIN"))
	start := time.Now()
	for time.Since(start) < 2*time.Second {
		time.Sleep(250 * time.Millisecond)
		next := pipeline(t, base, r.Baton, "INSERT INTO t VALUES (1)")
		if next.status != http.StatusOK {
			if next.status != http.StatusBadRequest || !strings.Contains(next.body, "invalid or expired baton") {
				t.Fatalf("want 400 invalid or expired baton, got %d %s", next.status, next.body)
			}
			if time.Since(start) < 1500*time.Millisecond {
				t.Fatalf("stream ended after %s, before its lifetime", time.Since(start))
			}
			if n := count(t, base); n != "0" {
				t.Fatalf("rows after the rollback: %s, want 0", n)
			}
			return
		}
		r = mustOK(t, next)
	}
	t.Fatal("the stream outlived SQLITELESS_MAX_TX_LIFETIME")
}

// A statement running past SQLITELESS_STATEMENT_TIMEOUT is stopped.
func TestStatementTimeoutStopsQuery(t *testing.T) {
	base := startQuicSQL(t, Tuning{StatementTimeout: 500 * time.Millisecond})
	start := time.Now()
	r := pipeline(t, base, nil, slowSQL)
	took := time.Since(start)
	if r.status != http.StatusOK || len(r.Result) != 1 || r.Result[0].Type != "error" || r.Result[0].Error.Message != "statement timed out" {
		t.Fatalf("slow query after %s: want the error statement timed out, got %d %s", took, r.status, r.body)
	}
	if took > 5*time.Second {
		t.Fatalf("slow query stopped only after %s", took)
	}
}

// Past SQLITELESS_MAX_SESSIONS open streams, a new one is refused.
func TestMaxSessionsCapsStreams(t *testing.T) {
	base := startQuicSQL(t, Tuning{MaxSessions: 2})
	for i := 0; i < 2; i++ {
		if r := mustOK(t, pipeline(t, base, nil, "SELECT 1")); r.Baton == nil {
			t.Fatal("no baton: the stream closed")
		}
	}
	r := pipeline(t, base, nil, "SELECT 1")
	if r.status != http.StatusServiceUnavailable || !strings.Contains(r.body, "too many open sessions") {
		t.Fatalf("third stream: want 503 too many open sessions, got %d %s", r.status, r.body)
	}
}

// Past SQLITELESS_MAX_CONCURRENT_REQUESTS requests in flight, another is refused.
func TestMaxConcurrentRequests(t *testing.T) {
	base := startQuicSQL(t, Tuning{MaxConcurrent: 1, StatementTimeout: 3 * time.Second})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		body := `{"requests":[{"type":"execute","stmt":{"sql":"` + slowSQL + `"}}]}`
		if r, err := http.Post(base+"/v2/pipeline", "application/json", strings.NewReader(body)); err == nil {
			io.Copy(io.Discard, r.Body)
			r.Body.Close()
		}
	}()
	defer wg.Wait()
	time.Sleep(500 * time.Millisecond) // the slow query is running
	r := pipeline(t, base, nil, "SELECT 1")
	if r.status != http.StatusServiceUnavailable || !strings.Contains(r.body, "too many concurrent requests") {
		t.Fatalf("second request: want 503 too many concurrent requests, got %d %s", r.status, r.body)
	}
}
