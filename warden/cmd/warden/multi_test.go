package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/nquandt/sqliteless/warden/sqlitetrack"
)

func TestPrefixFor(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"db/default/app", "app"}:   "db/default/app", // the one-database layout
		{"db/default/app", "notes"}: "db/default/notes",
		{"db/kanban/app/", "a"}:     "db/kanban/a",
		{"app", "a"}:                "a",
	} {
		if got := prefixFor(in[0], in[1]); got != want {
			t.Errorf("prefixFor(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func TestPickDB(t *testing.T) {
	t.Setenv("WARDEN_DB", "/data/app.db")
	base := sqlitetrack.Config{DBPath: "/data/app.db", Prefix: "db/p/app", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	c, rest, err := pickDB(base, nil, []string{"-o", "x.db"})
	if err != nil || c.Prefix != "db/p/app" || c.DBPath != "/data/app.db" || strings.Join(rest, " ") != "-o x.db" {
		t.Fatalf("one database: %+v %v %v", c, rest, err)
	}
	if _, _, err := pickDB(base, nil, []string{"--db", "a"}); err == nil {
		t.Error("--db with one database: want an error")
	}
	names := []string{"a", "b"}
	if _, _, err := pickDB(base, names, []string{"-o", "x.db"}); err == nil || !strings.Contains(err.Error(), "--db") {
		t.Errorf("several databases without --db: %v", err)
	}
	if _, _, err := pickDB(base, names, []string{"--db=c"}); err == nil {
		t.Error("unknown --db: want an error")
	}
	for _, args := range [][]string{{"--db", "b", "--list"}, {"--list", "--db=b"}} {
		c, rest, err = pickDB(base, names, args)
		if err != nil || c.Prefix != "db/p/b" || c.DBPath != "/data/b/b.db" || strings.Join(rest, " ") != "--list" {
			t.Errorf("%v: %+v %v %v", args, c.Prefix, rest, err)
		}
	}
}
