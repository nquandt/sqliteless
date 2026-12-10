package serve

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// fakeEntra signs tokens and serves its JWKS, like login.microsoftonline.com.
type fakeEntra struct {
	key  *rsa.PrivateKey
	keys *httptest.Server
}

func newFakeEntra(t *testing.T) *fakeEntra {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeEntra{key: key}
	f.keys = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"},
		}})
	}))
	t.Cleanup(f.keys.Close)
	return f
}

func (f *fakeEntra) token(t *testing.T, key *rsa.PrivateKey, iss, aud string, extra map[string]any) string {
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	std := jwt.Claims{Issuer: iss, Audience: jwt.Audience{aud}, Subject: "s",
		Expiry: jwt.NewNumericDate(time.Now().Add(time.Hour)), IssuedAt: jwt.NewNumericDate(time.Now())}
	raw, err := jwt.Signed(sig).Claims(std).Claims(extra).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestGatewayEntra(t *testing.T) {
	f := newFakeEntra(t)
	const client, tenant = "11111111-1111-1111-1111-111111111111", "tenant"
	iss := "https://issuer.test/" + tenant + "/v2.0"

	var gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		io.WriteString(w, "upstream "+r.URL.Path)
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)

	o := Options{DBName: "app", Entra: &Entra{ClientID: client, TenantID: tenant, Issuer: iss, KeysURL: f.keys.URL},
		Explorer: fstest.MapFS{"index.html": {Data: []byte("<h1>explorer</h1>")}}}
	g := NewGateway(context.Background(), o, u, slog.New(slog.NewTextHandler(io.Discard, nil)))
	g.writeToken, g.readToken = "internal-write", "internal-read"

	do := func(path, bearer string) (int, string) {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"sql":"select 1"}`))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	roles := func(r ...string) map[string]any {
		return map[string]any{"roles": r, "oid": "o1", "preferred_username": "dev@example.test", "azp": client}
	}

	cases := []struct {
		name, bearer string
		code         int
		auth         string
	}{
		{"no token", "", 401, ""},
		{"static token", "0123456789abcdefghij", 401, ""},
		{"wrong signer", f.token(t, other, iss, client, roles(RoleWrite)), 401, ""},
		{"wrong audience", f.token(t, f.key, iss, "api://someone-else", roles(RoleWrite)), 401, ""},
		{"wrong issuer", f.token(t, f.key, "https://evil.test/v2.0", client, roles(RoleWrite)), 401, ""},
		{"no role", f.token(t, f.key, iss, client, roles()), 403, ""},
		{"reader", f.token(t, f.key, iss, client, roles(RoleRead)), 200, "Bearer internal-read"},
		{"writer", f.token(t, f.key, iss, client, roles(RoleRead, RoleWrite)), 200, "Bearer internal-write"},
	}
	for _, c := range cases {
		gotAuth = ""
		code, body := do("/app/query", c.bearer)
		if code != c.code || gotAuth != c.auth {
			t.Errorf("%s: got %d %q (upstream auth %q), want %d %q", c.name, code, body, gotAuth, c.code, c.auth)
		}
	}

	if code, _ := do("/_health", ""); code != 200 {
		t.Errorf("health without token: %d", code)
	}
	if code, body := do("/_explorer/", ""); code != 200 || !strings.Contains(body, "explorer") {
		t.Errorf("explorer: %d %s", code, body)
	}
	if code, body := do("/_explorer/tables/notes", ""); code != 200 || !strings.Contains(body, "explorer") {
		t.Errorf("explorer deep link: %d %s", code, body)
	}
	code, body := do(configPath, "")
	if code != 200 || !strings.Contains(body, `"scope":"api://`+client+`/access_as_user"`) || !strings.Contains(body, `"mode":"entra"`) {
		t.Errorf("config: %d %s", code, body)
	}
	code, body = do(whoamiPath, f.token(t, f.key, iss, client, roles(RoleRead)))
	if code != 200 || !strings.Contains(body, `"level":"read-only"`) || !strings.Contains(body, "dev@example.test") {
		t.Errorf("whoami: %d %s", code, body)
	}
}

func TestGatewayPassThrough(t *testing.T) {
	var gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	g := NewGateway(context.Background(), Options{DBName: "app", Token: "0123456789abcdef-rw"}, u,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	r := httptest.NewRequest("POST", "/app/query", nil)
	r.Header.Set("Authorization", "Bearer 0123456789abcdef-rw")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if gotAuth != "Bearer 0123456789abcdef-rw" {
		t.Errorf("token mode must pass the token through, upstream got %q", gotAuth)
	}

	w = httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest("GET", "/_explorer/", nil))
	if w.Code != 404 {
		t.Errorf("explorer off: want 404, got %d", w.Code)
	}
}

func TestGatewayStatus(t *testing.T) {
	st := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"level":"warn"}`))
	}))
	defer st.Close()
	up, _ := url.Parse("http://127.0.0.1:1")
	g := NewGateway(context.Background(), Options{DBName: "app", Token: "0123456789abcdef-rw", ReadToken: "0123456789abcdef-ro", StatusURL: st.URL}, up,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, c := range []struct {
		auth string
		want int
	}{{"", 401}, {"Bearer wrong-token-0123456", 401}, {"Bearer 0123456789abcdef-ro", 200}, {"Bearer 0123456789abcdef-rw", 200}} {
		r := httptest.NewRequest("GET", statusPath, nil)
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != c.want || (c.want == 200 && !strings.Contains(w.Body.String(), "warn")) {
			t.Errorf("%q: %d %s", c.auth, w.Code, w.Body)
		}
	}
}

func TestLimitsConfig(t *testing.T) {
	cfg, err := Config(Options{DBName: "app", DBPath: "/nonexistent/app.db", Open: true, Listen: "127.0.0.1:1", MemoryLimit: 512 << 20, MaxDBBytes: 512 << 20})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"max_result_bytes: 16777216", "max_export_bytes: 67108864", "hard_heap_limit: 67108864", "max_page_count: 131072"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config lacks %q:\n%s", want, cfg)
		}
	}
}

func TestGatewayRootPaths(t *testing.T) {
	var got string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.URL.Path }))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	g := NewGateway(context.Background(), Options{DBName: "todo", Open: true}, u, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for in, want := range map[string]string{"/v2/pipeline": "/todo/v2/pipeline", "/v3": "/todo/v3", "/query": "/todo/query", "/todo/query": "/todo/query"} {
		g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", in, nil))
		if got != want {
			t.Errorf("%s: upstream got %s, want %s", in, got, want)
		}
	}
}
