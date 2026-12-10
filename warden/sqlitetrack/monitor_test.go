package sqlitetrack

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMonitorLevels(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "app.db")
	if err := os.WriteFile(db, make([]byte, 900), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Config{DBPath: db, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	c.MaxDBBytes = 10_000
	if s := newMonitor(c).check(); s.Level != "ok" || s.DBBytes != 900 {
		t.Errorf("small db: %+v", s)
	}
	c.MaxDBBytes = 1_100 // 82%
	if s := newMonitor(c).check(); s.Level != "warn" || !strings.Contains(s.Messages[0], "limit") {
		t.Errorf("82%%: %+v", s)
	}
	os.WriteFile(db+"-wal", make([]byte, 200), 0o644) // the WAL doesn't count against the cap
	if s := newMonitor(c).check(); s.Level != "warn" || s.WALBytes != 200 {
		t.Errorf("wal: %+v", s)
	}
	c.MaxDBBytes = 900 // at the cap
	if s := newMonitor(c).check(); s.Level != "critical" || !strings.Contains(s.Messages[0], "reached") {
		t.Errorf("full: %+v", s)
	}
}
