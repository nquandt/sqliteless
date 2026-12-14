package serve

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadOnlySQL(t *testing.T) {
	cases := map[string]bool{
		"SELECT * FROM t":                      true,
		"  -- c\n /* x */ select 1;":           true,
		"VALUES (1)":                           true,
		"EXPLAIN QUERY PLAN SELECT 1":          true,
		"WITH a AS (SELECT 1) SELECT * FROM a": true,
		"BEGIN":                                true,
		"BEGIN DEFERRED":                       true,
		"BEGIN TRANSACTION READONLY":           true,
		"COMMIT":                               true,
		"ROLLBACK":                             true,
		"PRAGMA user_version":                  true,
		"SELECT 'DELETE FROM t; DROP TABLE t'": true,
		"SELECT \"insert\" FROM t":             true,
		"":                                     true,
		"BEGIN IMMEDIATE":                      false,
		"begin exclusive transaction":          false,
		"INSERT INTO t VALUES (1)":             false,
		"insert or replace into t values (1)":  false,
		"UPDATE t SET a = 1":                   false,
		"DELETE FROM t":                        false,
		"REPLACE INTO t VALUES (1)":            false,
		"CREATE TABLE t (a)":                   false,
		"ALTER TABLE t ADD COLUMN b":           false,
		"DROP TABLE t":                         false,
		"VACUUM":                               false,
		"ANALYZE":                              false,
		"PRAGMA user_version = 2":              false,
		"PRAGMA journal_mode(WAL)":             false,
		"WITH a AS (SELECT 1) INSERT INTO t SELECT * FROM a": false,
		"SELECT 1; DELETE FROM t":                            false,
		"/* SELECT */ DELETE FROM t":                         false,
		"\"t\"":                                              false,
	}
	for sql, want := range cases {
		if got := readOnlySQL(sql); got != want {
			t.Errorf("readOnlySQL(%q) = %v, want %v", sql, got, want)
		}
	}
}

func TestFencedAllows(t *testing.T) {
	cases := []struct {
		ep, body string
		want     bool
	}{
		{"pipeline", `{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"SELECT 1"}},{"type":"close"}]}`, true},
		{"pipeline", `{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"INSERT INTO t VALUES (1)"}},{"type":"close"}]}`, false},
		{"pipeline", `{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"BEGIN IMMEDIATE"}}]}`, false},
		// an open stream may hold a transaction: it passes, writes included
		{"pipeline", `{"baton":"abc","requests":[{"type":"execute","stmt":{"sql":"INSERT INTO t VALUES (1)"}},{"type":"execute","stmt":{"sql":"COMMIT"}}]}`, true},
		{"pipeline", `{"baton":null,"requests":[{"type":"batch","batch":{"steps":[{"stmt":{"sql":"BEGIN DEFERRED"}},{"stmt":{"sql":"SELECT 1"}},{"stmt":{"sql":"COMMIT"}}]}}]}`, true},
		{"pipeline", `{"baton":null,"requests":[{"type":"batch","batch":{"steps":[{"stmt":{"sql":"BEGIN IMMEDIATE"}},{"stmt":{"sql":"INSERT INTO t VALUES (1)"}},{"stmt":{"sql":"COMMIT"}}]}}]}`, false},
		{"pipeline", `{"baton":null,"requests":[{"type":"sequence","sql":"SELECT 1; SELECT 2"}]}`, true},
		{"pipeline", `{"baton":null,"requests":[{"type":"sequence","sql":"CREATE TABLE t (a); SELECT 1"}]}`, false},
		{"pipeline", `{"baton":null,"requests":[{"type":"store_sql","sql_id":1,"sql":"SELECT 1"},{"type":"execute","stmt":{"sql_id":1}}]}`, true},
		{"pipeline", `{"baton":null,"requests":[{"type":"store_sql","sql_id":1,"sql":"DELETE FROM t"},{"type":"execute","stmt":{"sql_id":1}}]}`, false},
		{"pipeline", `{"baton":null,"requests":[{"type":"execute","stmt":{"sql_id":7}}]}`, false},
		{"pipeline", `{"baton":null,"requests":[{"type":"session_start"}]}`, false},
		{"pipeline", `{"baton":null,"requests":[{"type":"describe","sql":"DELETE FROM t"},{"type":"get_autocommit"}]}`, true},
		{"pipeline", `not json`, true},
		{"cursor", `{"baton":null,"batch":{"steps":[{"stmt":{"sql":"SELECT 1"}}]}}`, true},
		{"cursor", `{"baton":null,"batch":{"steps":[{"stmt":{"sql":"UPDATE t SET a = 1"}}]}}`, false},
		{"cursor", `{"baton":"abc","batch":{"steps":[{"stmt":{"sql":"UPDATE t SET a = 1"}}]}}`, true},
		{"query", `{"sql":"SELECT 1"}`, true},
		{"query", `{"sql":"INSERT INTO t VALUES (1)"}`, false},
		{"query", `{"statements":[{"sql":"SELECT 1"},{"sql":"DELETE FROM t"}]}`, false},
	}
	for _, c := range cases {
		if got := fencedAllows(c.ep, []byte(c.body)); got != c.want {
			t.Errorf("fencedAllows(%s, %s) = %v, want %v", c.ep, c.body, got, c.want)
		}
	}
}

func TestEndpointOf(t *testing.T) {
	for p, want := range map[string]string{
		"/app/v2/pipeline": "pipeline", "/app/v3/cursor": "cursor", "/app/query": "query",
		"/app/changeset/apply": "write", "/app/blob/write": "write", "/app/blob/read": "",
		"/app/export": "", "/app/backup": "", "/app/v2": "", "/_health": "",
	} {
		if got := endpointOf(p); got != want {
			t.Errorf("endpointOf(%q) = %q, want %q", p, got, want)
		}
	}
}

// TestGatewayFence: with the fence up, new writes get 503 and Retry-After
// without reaching quicSQL; reads and open streams pass with their body whole.
func TestGatewayFence(t *testing.T) {
	var hits atomic.Int64
	var lastBody atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		lastBody.Store(string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"baton":null,"results":[]}`))
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	fence := &Fence{}
	g := NewGateway(context.Background(), Options{DBName: "app", Open: true, Fence: fence}, u,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	gw := httptest.NewServer(g)
	defer gw.Close()

	post := func(path, body string) *http.Response {
		t.Helper()
		res, err := http.Post(gw.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(res.Body)
		res.Body.Close()
		return res
	}
	write := `{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"INSERT INTO t VALUES (1)"}},{"type":"close"}]}`
	read := `{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"SELECT * FROM t"}},{"type":"close"}]}`
	inTx := `{"baton":"b1","requests":[{"type":"execute","stmt":{"sql":"COMMIT"}}]}`

	// open: everything passes
	if res := post("/v2/pipeline", write); res.StatusCode != 200 || hits.Load() != 1 {
		t.Fatalf("open fence: status %d, hits %d", res.StatusCode, hits.Load())
	}

	fence.Close(time.Second)
	if !fence.Closed() {
		t.Fatal("fence not closed")
	}
	for _, c := range []struct{ path, body string }{
		{"/v2/pipeline", write},
		{"/app/v3/pipeline", write},
		{"/v3/cursor", `{"baton":null,"batch":{"steps":[{"stmt":{"sql":"DELETE FROM t"}}]}}`},
		{"/query", `{"sql":"UPDATE t SET a = 2"}`},
		{"/app/changeset/apply", `xx`},
	} {
		t0 := time.Now()
		res := post(c.path, c.body)
		if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") == "" {
			t.Errorf("%s %s: status %d, Retry-After %q; want 503 with Retry-After", c.path, c.body, res.StatusCode, res.Header.Get("Retry-After"))
		}
		if d := time.Since(t0); d > 500*time.Millisecond {
			t.Errorf("refusal took %v", d)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("refused writes reached quicSQL: %d hits", hits.Load())
	}
	for i, body := range []string{read, inTx} {
		if res := post("/v2/pipeline", body); res.StatusCode != 200 {
			t.Fatalf("pass %d: status %d", i, res.StatusCode)
		}
		if got := lastBody.Load(); got != body {
			t.Fatalf("pass %d: quicSQL got body %q, want %q", i, got, body)
		}
	}
	// health and other GETs still pass
	if res, err := http.Get(gw.URL + "/_health"); err != nil || res.StatusCode != 200 {
		t.Fatalf("health: %v %v", res, err)
	}

	// an over-cap body is not read past the cap
	g.opts.MemoryLimit = 1 // LimitsFor: request cap at its 4 MiB floor
	big := `{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"SELECT '` + strings.Repeat("x", 5<<20) + `'"}}]}`
	if res := post("/v2/pipeline", big); res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("big body: status %d, want 413", res.StatusCode)
	}
}

// TestFenceCloseWaits: Close waits for requests let through before it, up to
// its timeout.
func TestFenceCloseWaits(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = w.Write([]byte(`{}`))
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	fence := &Fence{}
	g := NewGateway(context.Background(), Options{DBName: "app", Open: true, Fence: fence}, u,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	gw := httptest.NewServer(g)
	defer gw.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := http.Post(gw.URL+"/v2/pipeline", "application/json",
			strings.NewReader(`{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"INSERT INTO t VALUES (1)"}}]}`))
		if err == nil {
			res.Body.Close()
		}
	}()
	for fence.inflight.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	go func() { time.Sleep(100 * time.Millisecond); close(release) }()
	t0 := time.Now()
	fence.Close(5 * time.Second)
	if d := time.Since(t0); d < 80*time.Millisecond || d > 2*time.Second {
		t.Fatalf("Close returned after %v; want once the in-flight write finished (~100ms)", d)
	}
	<-done

	// a stuck request does not hold Close past its timeout
	f2 := &Fence{}
	f2.inflight.Add(1)
	t0 = time.Now()
	f2.Close(50 * time.Millisecond)
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("Close waited %v past its timeout", d)
	}
	var nilFence *Fence
	nilFence.Close(time.Second)
	if nilFence.Closed() {
		t.Fatal("nil fence closed")
	}
}
