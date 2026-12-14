package sqlitetrack

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nquandt/sqliteless/warden/sysmem"
)

// Status is what /status (and the gateway's /_sqliteless/status) reports:
// how close the replica is to its size, disk and memory limits.
type Status struct {
	Level      string    `json:"level"` // ok | warn | critical
	Messages   []string  `json:"messages,omitempty"`
	DBBytes    int64     `json:"db_bytes"`               // pages in use, WAL included (what the cap counts)
	WALBytes   int64     `json:"wal_bytes"`              // its WAL (checkpointed into the file over time)
	MaxDBBytes int64     `json:"max_db_bytes,omitempty"` // SQLITELESS_MAX_DB_SIZE
	DiskTotal  int64     `json:"disk_total_bytes,omitempty"`
	DiskFree   int64     `json:"disk_free_bytes,omitempty"`
	MemUsed    int64     `json:"memory_used_bytes,omitempty"` // heaps and stacks, not file cache
	MemLimit   int64     `json:"memory_limit_bytes,omitempty"`
	CheckedAt  time.Time `json:"checked_at"`
}

const (
	dbWarn, dbCritical = 0.80, 0.95 // of MaxDBBytes
	diskCritical       = 64 << 20   // free bytes
	diskWarnMin        = 256 << 20  // free bytes; also warn below the database's own size
	memWarn            = 0.70       // of MemoryLimit
)

// monitor checks the limits every interval, logs when the level changes (and
// every 10 minutes while it isn't ok), and asks for a graceful restart when
// memory stays above the restart threshold.
type monitor struct {
	c        Config
	log      *slog.Logger
	mu       sync.Mutex
	last     Status
	pressure chan struct{} // closed once: hand over and restart before the kernel kills us
	// size returns page_count * page_size (WAL included); nil or an error
	// falls back to the file's size.
	size func() (int64, error)
	// every is the limits check's interval (Config.MonitorInterval; 15 s).
	every time.Duration
}

func newMonitor(c Config) *monitor {
	m := &monitor{c: c, log: c.Log, pressure: make(chan struct{}), every: c.MonitorInterval}
	if m.every <= 0 {
		m.every = 15 * time.Second
	}
	m.last = m.check()
	return m
}

func (m *monitor) Status() Status { m.mu.Lock(); defer m.mu.Unlock(); return m.last }

func (m *monitor) check() Status {
	s := Status{Level: "ok", CheckedAt: time.Now().UTC(), MaxDBBytes: m.c.MaxDBBytes, MemLimit: m.c.MemoryLimit}
	if fi, err := os.Stat(m.c.DBPath); err == nil {
		s.DBBytes = fi.Size()
	}
	if m.size != nil {
		if n, err := m.size(); err == nil {
			s.DBBytes = n
		}
	}
	if fi, err := os.Stat(m.c.DBPath + "-wal"); err == nil {
		s.WALBytes = fi.Size()
	}
	s.DiskTotal, s.DiskFree = sysmem.Disk(filepath.Dir(m.c.DBPath))
	s.MemUsed = sysmem.Used()

	raise := func(level, msg string) {
		if level == "critical" || s.Level == "ok" {
			s.Level = level
		}
		s.Messages = append(s.Messages, msg)
	}
	bigger := "Move to a larger replica size, or delete or archive data."
	if s.MaxDBBytes > 0 {
		f := float64(s.DBBytes) / float64(s.MaxDBBytes)
		switch {
		case f >= 0.999:
			raise("critical", fmt.Sprintf("The database has reached its %s limit: writes that add data fail with \"database or disk is full\". %s",
				sysmem.Human(s.MaxDBBytes), bigger))
		case f >= dbCritical:
			raise("critical", fmt.Sprintf("The database is %s, %.0f%% of its %s limit: writes that add data will soon fail. %s",
				sysmem.Human(s.DBBytes), f*100, sysmem.Human(s.MaxDBBytes), bigger))
		case f >= dbWarn:
			raise("warn", fmt.Sprintf("The database is %s, %.0f%% of its %s limit for this replica size. %s",
				sysmem.Human(s.DBBytes), f*100, sysmem.Human(s.MaxDBBytes), bigger))
		}
	}
	// Free disk matters relative to the database: a restore, a VACUUM or a
	// burst of writes needs room on the order of its size. (statfs may show
	// the node's disk rather than the replica's share, so the size cap above
	// is the main guard.)
	if s.DiskTotal > 0 {
		switch {
		case s.DiskFree < diskCritical:
			raise("critical", fmt.Sprintf("Only %s of local disk is free. %s", sysmem.Human(s.DiskFree), bigger))
		case s.DiskFree < diskWarnMin || s.DiskFree < s.DBBytes+s.WALBytes:
			raise("warn", fmt.Sprintf("Only %s of local disk is free, for a %s database. %s",
				sysmem.Human(s.DiskFree), sysmem.Human(s.DBBytes), bigger))
		}
	}
	if s.MemLimit > 0 && float64(s.MemUsed) >= memWarn*float64(s.MemLimit) {
		raise("warn", fmt.Sprintf("Memory use is %s of %s. Large query results use the most; page through them, or move to a larger size.",
			sysmem.Human(s.MemUsed), sysmem.Human(s.MemLimit)))
	}
	return s
}

// run checks limits every m.every (15 s) and memory every second until stop
// closes.
func (m *monitor) run(stop <-chan struct{}) {
	slow := time.NewTicker(m.every)
	fast := time.NewTicker(time.Second)
	defer slow.Stop()
	defer fast.Stop()
	var lastLog time.Time
	high := 0
	restartAt := int64(float64(m.c.MemoryLimit) * m.c.MemoryRestartAt)
	for {
		select {
		case <-stop:
			return
		case <-slow.C:
			s := m.check()
			m.mu.Lock()
			prev := m.last.Level
			m.last = s
			m.mu.Unlock()
			if s.Level != prev || (s.Level != "ok" && time.Since(lastLog) > 10*time.Minute) {
				lastLog = time.Now()
				attrs := []any{"level", s.Level, "db_bytes", s.DBBytes, "max_db_bytes", s.MaxDBBytes,
					"disk_free", s.DiskFree, "memory_used", s.MemUsed, "memory_limit", s.MemLimit}
				for _, msg := range s.Messages {
					m.log.Warn("limits: "+msg, attrs...)
				}
				if s.Level == "ok" {
					m.log.Info("limits ok", attrs...)
				}
			}
		case <-fast.C:
			if restartAt <= 0 {
				continue
			}
			used := sysmem.Used()
			if used < restartAt {
				high = 0
				continue
			}
			if high++; high == 3 {
				m.log.Error("memory near the limit: handing over and restarting before the platform kills the container",
					"memory_used", used, "memory_limit", m.c.MemoryLimit)
				close(m.pressure)
				return
			}
		}
	}
}
