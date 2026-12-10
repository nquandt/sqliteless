// Package sysmem reads the container's memory limit and use (cgroup v2 or
// v1) and a directory's disk use, so warden can size quicSQL's limits to the
// replica and warn before the platform kills or evicts it.
package sysmem

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Root is the cgroup file system root (tests point it elsewhere).
var Root = "/sys/fs/cgroup"

// Limit returns the container's memory limit in bytes, or 0 if there is none
// (or it can't be read).
func Limit() int64 {
	// cgroup v2
	if b, err := os.ReadFile(filepath.Join(Root, "memory.max")); err == nil {
		s := strings.TrimSpace(string(b))
		if s == "max" {
			return 0
		}
		n, _ := strconv.ParseInt(s, 10, 64)
		return n
	}
	// cgroup v1: "no limit" is a huge number.
	if b, err := os.ReadFile(filepath.Join(Root, "memory", "memory.limit_in_bytes")); err == nil {
		n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if n <= 0 || n >= 1<<60 {
			return 0
		}
		return n
	}
	return 0
}

// Used returns the memory the kernel can't simply drop under pressure:
// anonymous memory (heaps, stacks) and shared memory. File cache, which fills
// up to the limit and is reclaimed as needed, is not counted.
func Used() int64 {
	if st, err := stat(filepath.Join(Root, "memory.stat")); err == nil { // v2
		return st["anon"] + st["shmem"]
	}
	if st, err := stat(filepath.Join(Root, "memory", "memory.stat")); err == nil { // v1
		return st["total_rss"] + st["total_shmem"]
	}
	return 0
}

func stat(path string) (map[string]int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m := map[string]int64{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err == nil {
			m[k] = n
		}
	}
	return m, sc.Err()
}

// Disk returns the total and free bytes of the file system holding dir.
func Disk(dir string) (total, free int64) {
	var s syscall.Statfs_t
	if syscall.Statfs(dir, &s) != nil {
		return 0, 0
	}
	return int64(s.Blocks) * int64(s.Bsize), int64(s.Bavail) * int64(s.Bsize)
}

// ParseSize reads a byte size: 1048576, 512Mi, 512MiB, 1Gi, 1.5GiB, 500MB, 2G.
// Binary and decimal suffixes are both accepted; "" is 0.
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	units := []struct {
		suffix string
		mult   float64
	}{
		{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
		{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40},
		{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12},
		{"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"B", 1},
	}
	mult := 1.0
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.mult
			break
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(f * mult), nil
}

// Human formats bytes as KiB/MiB/GiB.
func Human(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
