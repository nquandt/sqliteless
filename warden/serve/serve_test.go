package serve

import (
	"strings"
	"testing"
)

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
