//go:build quicsql

package serve

// Several databases against quicSQL itself: the generated config loads, and
// quicSQL keeps each database's tokens to that database.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quicsql.net/config"
	"quicsql.net/serverd"
)

func TestMultiQuicSQLIsolation(t *testing.T) {
	dir := t.TempDir()
	o := Options{DataDir: dir, Databases: []Database{
		{Name: "a", Token: "0123456789abcdef-a", ReadToken: "0123456789abcdef-ra", Fence: &Fence{}},
		{Name: "b-2", Token: "0123456789abcdef-b", Fence: &Fence{}},
	}}
	for i, d := range o.Databases {
		o.Databases[i].Path = filepath.Join(dir, d.Name, d.Name+".db")
		_ = os.MkdirAll(filepath.Dir(o.Databases[i].Path), 0o755)
		if err := os.WriteFile(o.Databases[i].Path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o.Listen = l.Addr().String()
	l.Close()
	yaml, err := Config(o)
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
	g := NewGateway(context.Background(), o, &url.URL{Scheme: "http", Host: o.Listen}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	gw := httptest.NewServer(g)
	defer gw.Close()

	q := func(db, tok, sql string) (int, string) {
		req, _ := http.NewRequest("POST", gw.URL+"/"+db+"/query", strings.NewReader(`{"sql":"`+sql+`"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			res, err := http.DefaultClient.Do(req.Clone(context.Background()))
			if err == nil {
				b, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != http.StatusBadGateway || time.Now().After(deadline) {
					return res.StatusCode, string(b)
				}
			} else if time.Now().After(deadline) {
				t.Fatal(err)
			}
			req.Body = io.NopCloser(strings.NewReader(`{"sql":"` + sql + `"}`))
		}
	}
	const ta, tra, tb = "0123456789abcdef-a", "0123456789abcdef-ra", "0123456789abcdef-b"
	for _, c := range []struct {
		db, tok, sql string
		code         int
	}{
		{"a", ta, "CREATE TABLE t(v TEXT)", 200},
		{"b-2", tb, "CREATE TABLE u(v TEXT)", 200},
		{"a", ta, "INSERT INTO t VALUES ('in a')", 200},
		{"b-2", ta, "SELECT 1", 403},                       // a's token on b
		{"a", tb, "SELECT 1", 403},                         // b's token on a
		{"b-2", tra, "SELECT 1", 403},                      // a's read token on b
		{"a", tra, "INSERT INTO t VALUES ('reader')", 403}, // read-only
		{"a", tra, "SELECT count(*) FROM t", 200},
		{"b-2", tb, "SELECT count(*) FROM t", 200}, // no table t in b: an SQL error, but authorized
	} {
		code, body := q(c.db, c.tok, c.sql)
		if code != c.code {
			t.Errorf("%s on %s with %s: got %d %s, want %d", c.sql, c.db, c.tok, code, body, c.code)
		}
		if c.db == "b-2" && strings.Contains(c.sql, "FROM t") && !strings.Contains(body, "no such table") {
			t.Errorf("b sees a's table: %d %s", code, body)
		}
	}
	// a's fence: writes to a refused at the gateway, b still writes.
	o.Databases[0].Fence.Close(0)
	if code, body := q("a", ta, "INSERT INTO t VALUES ('fenced')"); code != 503 {
		t.Errorf("fenced a: %d %s", code, body)
	}
	if code, body := q("b-2", tb, "INSERT INTO u VALUES ('b')"); code != 200 {
		t.Errorf("b while a is fenced: %d %s", code, body)
	}
}
