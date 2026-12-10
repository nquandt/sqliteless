package sqlitetrack

import (
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/benbjohnson/litestream"
	_ "modernc.org/sqlite"
)

func TestOneFrameWALKeepsSalts(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.db")
	db, _ := sql.Open("sqlite", p)
	db.Exec("PRAGMA journal_mode=WAL")
	db.Exec("CREATE TABLE t(x)")
	db.Exec("INSERT INTO t VALUES (0)")
	db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	db.Close()
	os.Remove(p + "-wal")
	os.Remove(p + "-shm")

	f, _ := os.ReadFile(p)
	ps := int(binary.BigEndian.Uint16(f[16:]))
	nPages := uint32(len(f) / ps)
	bo := binary.LittleEndian
	h := make([]byte, 32)
	binary.BigEndian.PutUint32(h[0:], 0x377f0682)
	binary.BigEndian.PutUint32(h[4:], 3007000)
	binary.BigEndian.PutUint32(h[8:], uint32(ps))
	binary.BigEndian.PutUint32(h[12:], 1)
	binary.BigEndian.PutUint32(h[16:], 0xdeadbeef)
	binary.BigEndian.PutUint32(h[20:], 0x12345678)
	s0, s1 := litestream.WALChecksum(bo, 0, 0, h[:24])
	binary.BigEndian.PutUint32(h[24:], s0)
	binary.BigEndian.PutUint32(h[28:], s1)
	fh := make([]byte, 24)
	binary.BigEndian.PutUint32(fh[0:], 1)
	binary.BigEndian.PutUint32(fh[4:], nPages)
	copy(fh[8:16], h[16:24])
	s0, s1 = litestream.WALChecksum(bo, s0, s1, fh[:8])
	s0, s1 = litestream.WALChecksum(bo, s0, s1, f[:ps])
	binary.BigEndian.PutUint32(fh[16:], s0)
	binary.BigEndian.PutUint32(fh[20:], s1)
	wal := append(append(h, fh...), f[:ps]...)
	os.WriteFile(p+"-wal", wal, 0o644)

	db, _ = sql.Open("sqlite", p)
	defer db.Close()
	var frames int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&frames); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p + "-wal")
	t.Logf("wal size %d (frames %d) salt1 %x salt2 %x ckpt %d", len(b), (len(b)-32)/(ps+24), binary.BigEndian.Uint32(b[16:]), binary.BigEndian.Uint32(b[20:]), binary.BigEndian.Uint32(b[12:]))
	if binary.BigEndian.Uint32(b[16:]) != 0xdeadbeef || binary.BigEndian.Uint32(b[20:]) != 0x12345678 {
		t.Fatal("salts changed")
	}
	if !equal(b[32+24:32+24+ps], f[:ps]) {
		t.Fatal("frame 1 rewritten")
	}
	var n int
	var ic string
	db.QueryRow("SELECT count(*) FROM t").Scan(&n)
	db.QueryRow("PRAGMA integrity_check").Scan(&ic)
	if n != 2 || ic != "ok" {
		t.Fatalf("n=%d ic=%s", n, ic)
	}
}

func equal(a, b []byte) bool { return string(a) == string(b) }
