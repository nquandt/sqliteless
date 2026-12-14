package serve

import (
	"strings"
	"testing"
	"time"
)

func TestTuningFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	got, err := TuningFromEnv(env(nil))
	if err != nil || got != (Tuning{}) {
		t.Fatalf("unset: %+v, %v", got, err)
	}

	got, err = TuningFromEnv(env(map[string]string{
		EnvTxIdleTimeout:    "5s",
		EnvMaxTxLifetime:    " 1m ",
		EnvStatementTimeout: "1500ms",
		EnvMaxSessions:      "200",
		EnvMaxConcurrent:    "32",
	}))
	want := Tuning{TxIdleTimeout: 5 * time.Second, MaxTxLifetime: time.Minute, StatementTimeout: 1500 * time.Millisecond, MaxSessions: 200, MaxConcurrent: 32}
	if err != nil || got != want {
		t.Fatalf("set: %+v, %v", got, err)
	}

	for _, name := range []string{EnvTxIdleTimeout, EnvMaxTxLifetime, EnvStatementTimeout} {
		for _, v := range []string{"30", "abc", "0s", "-5s"} {
			if _, err := TuningFromEnv(env(map[string]string{name: v})); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: want an error naming the variable, got %v", name, v, err)
			}
		}
	}
	for _, name := range []string{EnvMaxSessions, EnvMaxConcurrent} {
		for _, v := range []string{"0", "-1", "1.5", "ten", "10s"} {
			if _, err := TuningFromEnv(env(map[string]string{name: v})); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: want an error naming the variable, got %v", name, v, err)
			}
		}
	}
}

func TestTuningConfig(t *testing.T) {
	o := Options{DBName: "app", DBPath: "/d/app.db", Listen: "127.0.0.1:1", Open: true}
	c, err := Config(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"tx_idle_timeout", "max_tx_lifetime", "statement_timeout", "max_sessions_per_db", "max_concurrent_per_db"} {
		if strings.Contains(c, key) {
			t.Errorf("unset: %s in the config (want quicSQL's default)\n%s", key, c)
		}
	}

	o.MemoryLimit = 512 << 20
	o.Tuning = Tuning{TxIdleTimeout: 5 * time.Second, MaxTxLifetime: time.Minute, StatementTimeout: 1500 * time.Millisecond, MaxSessions: 200, MaxConcurrent: 32}
	if c, err = Config(o); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"limits:\n", "  max_result_bytes: 16777216\n", "  tx_idle_timeout: 5s\n", "  max_tx_lifetime: 1m0s\n",
		"  statement_timeout: 1.5s\n", "  max_sessions_per_db: 200\n", "  max_concurrent_per_db: 32\n"} {
		if !strings.Contains(c, want) {
			t.Errorf("missing %q in\n%s", want, c)
		}
	}
	if strings.Count(c, "limits:") != 1 {
		t.Errorf("want one limits section:\n%s", c)
	}
}

func TestConfig(t *testing.T) {
	base := Options{DBName: "app", DBPath: "/data/app.db", Listen: "0.0.0.0:7775"}

	if _, err := Config(base); err == nil {
		t.Fatal("no token and not open: want an error")
	}

	open := base
	open.Open = true
	c, err := Config(open)
	if err != nil || strings.Contains(c, "auth") || strings.Contains(c, "grants") {
		t.Fatalf("open: err=%v\n%s", err, c)
	}

	withToken := open // a token wins over open
	withToken.Token = "0123456789abcdef-rw"
	withToken.ReadToken = "0123456789abcdef-ro"
	c, err = Config(withToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"auth: [bearer]", "principal: app, level: read-write", "principal: reader, level: read-only", "mode: rw"} {
		if !strings.Contains(c, want) {
			t.Errorf("missing %q in\n%s", want, c)
		}
	}
	if strings.Contains(c, withToken.Token) || strings.Contains(c, withToken.ReadToken) {
		t.Error("config contains a raw token")
	}

	for name, o := range map[string]Options{
		"short token": {DBName: "app", DBPath: "/d/a.db", Token: "short"},
		"st_ prefix":  {DBName: "app", DBPath: "/d/a.db", Token: "st_0123456789abcdef"},
		"same tokens": {DBName: "app", DBPath: "/d/a.db", Token: "0123456789abcdef", ReadToken: "0123456789abcdef"},
		"bad name":    {DBName: "App DB", DBPath: "/d/a.db", Open: true},
		"reader only": {DBName: "app", DBPath: "/d/a.db", ReadToken: "0123456789abcdef"},
	} {
		if _, err := Config(o); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
