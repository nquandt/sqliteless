package serve

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata/")

// TestSingleConfigGolden pins the quicSQL config of a one-database deployment
// byte for byte: several databases (Options.Databases) must not change it.
func TestSingleConfigGolden(t *testing.T) {
	cases := map[string]Options{
		"single-token": {DBName: "app", DBPath: "/data/app.db", Listen: "127.0.0.1:7776",
			Token: "0123456789abcdef-rw", ReadToken: "0123456789abcdef-ro"},
		"single-open": {DBName: "app", DBPath: "/data/app.db", Listen: "127.0.0.1:7776", Open: true},
		"single-limits": {DBName: "todo", DBPath: "/nonexistent/todo.db", Listen: "127.0.0.1:7776",
			Token: "0123456789abcdef-rw", MemoryLimit: 512 << 20, MaxDBBytes: 512 << 20,
			Tuning: Tuning{TxIdleTimeout: 5 * time.Second, MaxSessions: 200, MaxConcurrent: 32}},
	}
	for name, o := range cases {
		got, err := Config(o)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		path := filepath.Join("testdata", name+".yaml")
		if *update {
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s: config changed:\n--- got\n%s--- want\n%s", name, got, want)
		}
	}
}
