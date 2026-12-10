package sysmem

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"": 0, "1048576": 1 << 20, "512Mi": 512 << 20, "512MiB": 512 << 20,
		"1Gi": 1 << 30, "1.5GiB": 3 << 29, "500MB": 500e6, "2G": 2e9,
	} {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := ParseSize("lots"); err == nil {
		t.Error("ParseSize(lots) should fail")
	}
}

func TestCgroups(t *testing.T) {
	old := Root
	defer func() { Root = old }()

	v2 := t.TempDir()
	Root = v2
	os.WriteFile(filepath.Join(v2, "memory.max"), []byte("536870912\n"), 0o644)
	os.WriteFile(filepath.Join(v2, "memory.stat"), []byte("anon 100\nfile 9999\nshmem 5\n"), 0o644)
	if Limit() != 512<<20 || Used() != 105 {
		t.Errorf("v2: limit %d used %d", Limit(), Used())
	}
	os.WriteFile(filepath.Join(v2, "memory.max"), []byte("max\n"), 0o644)
	if Limit() != 0 {
		t.Errorf("v2 max: %d", Limit())
	}

	v1 := t.TempDir()
	Root = v1
	os.MkdirAll(filepath.Join(v1, "memory"), 0o755)
	os.WriteFile(filepath.Join(v1, "memory", "memory.limit_in_bytes"), []byte("9223372036854771712\n"), 0o644)
	os.WriteFile(filepath.Join(v1, "memory", "memory.stat"), []byte("cache 9999\nrss 1\ntotal_rss 200\ntotal_shmem 7\n"), 0o644)
	if Limit() != 0 || Used() != 207 {
		t.Errorf("v1: limit %d used %d", Limit(), Used())
	}
}
