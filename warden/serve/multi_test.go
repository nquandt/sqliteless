package serve

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestDatabaseNames(t *testing.T) {
	got, err := DatabaseNames(" todo, notes-2 ,x,")
	if err != nil || strings.Join(got, ",") != "todo,notes-2,x" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []string{"", " , ", "Todo", "todo,todo", "1db", "a_b", "a.b", "a--b", "a-", "-a",
		"_health", "_explorer", "v2", "query", "backup", "changes", "a/b", "../x",
		"abcdefghijabcdefghijabcdefghijabc"} {
		if _, err := DatabaseNames(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
	if EnvFor(EnvToken, "todo-list") != "SQLITELESS_TOKEN_TODO_LIST" {
		t.Error(EnvFor(EnvToken, "todo-list"))
	}
}

func TestDatabasesFromEnv(t *testing.T) {
	env := map[string]string{
		"SQLITELESS_TOKEN_A": "0123456789abcdef-a", "SQLITELESS_READ_TOKEN_A": "0123456789abcdef-ra",
		"SQLITELESS_TOKEN_B_2": "0123456789abcdef-b", "SQLITELESS_MAX_DB_SIZE_B_2": "1Mi",
	}
	dbs, err := DatabasesFromEnv([]string{"a", "b-2"}, "/data", func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if dbs[0].Path != "/data/a/a.db" || dbs[0].ReadToken != "0123456789abcdef-ra" || dbs[1].MaxDBBytes != 1<<20 || dbs[1].Token != "0123456789abcdef-b" {
		t.Fatalf("%+v", dbs)
	}
	env["SQLITELESS_MAX_DB_SIZE_A"] = "lots"
	if _, err := DatabasesFromEnv([]string{"a"}, "/data", func(k string) string { return env[k] }); err == nil {
		t.Error("bad size: want an error")
	}
}

func multiOpts() Options {
	return Options{Listen: "127.0.0.1:7776", DataDir: "/data", Databases: []Database{
		{Name: "a", Path: "/data/a/a.db", Token: "0123456789abcdef-a", ReadToken: "0123456789abcdef-ra"},
		{Name: "b", Path: "/data/b/b.db", Token: "0123456789abcdef-b", MaxDBBytes: 1 << 20},
	}}
}

func TestMultiConfig(t *testing.T) {
	o := multiOpts()
	o.MaxDBBytes = 512 << 20
	c, err := Config(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`data_dir: "/data"`,
		"- {name: app-a, methods:", "- {name: reader-a, methods:", "- {name: app-b, methods:",
		"  - name: a\n    backend: file\n    path: \"/data/a/a.db\"\n",
		"  - name: b\n    backend: file\n    path: \"/data/b/b.db\"\n",
		"pragmas: {max_page_count: 131072}", // a: the global cap
		"pragmas: {max_page_count: 256}",    // b: its own
		"      - {principal: app-a, level: read-write}\n      - {principal: reader-a, level: read-only}\n",
		"      - {principal: app-b, level: read-write}\n",
	} {
		if !strings.Contains(c, want) {
			t.Errorf("missing %q in\n%s", want, c)
		}
	}
	if strings.Contains(c, "name: app,") || strings.Contains(c, "principal: app,") {
		t.Errorf("several databases must not have the single-database principal:\n%s", c)
	}
	// b's grants must not name a's principals.
	if i := strings.Index(c, "  - name: b\n"); strings.Contains(c[i:], "app-a") {
		t.Errorf("b grants a's principal:\n%s", c)
	}

	bad := map[string]func(o *Options){
		"no token":        func(o *Options) { o.Databases[1].Token = "" },
		"shared token":    func(o *Options) { o.Databases[1].Token = o.Databases[0].Token },
		"shared reader":   func(o *Options) { o.Databases[1].ReadToken = o.Databases[0].ReadToken },
		"same rw and ro":  func(o *Options) { o.Databases[0].ReadToken = o.Databases[0].Token },
		"short token":     func(o *Options) { o.Databases[0].Token = "short" },
		"bad name":        func(o *Options) { o.Databases[0].Name = "A" },
		"reserved name":   func(o *Options) { o.Databases[0].Name = "export" },
		"twice":           func(o *Options) { o.Databases[1].Name = "a" },
		"open, one token": func(o *Options) { o.Open = true; o.Databases[1].Token = "" },
	}
	for name, f := range bad {
		o := multiOpts()
		o.Databases = append([]Database(nil), o.Databases...)
		f(&o)
		if _, err := Config(o); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	withTok := multiOpts()
	withTok.Open = true // a token wins, as with one database
	if c, err := Config(withTok); err != nil || !strings.Contains(c, "auth: [bearer]") {
		t.Errorf("open with tokens: %v\n%s", err, c)
	}
	open := multiOpts()
	open.Open = true
	for i := range open.Databases {
		open.Databases[i].Token, open.Databases[i].ReadToken = "", ""
	}
	if c, err := Config(open); err != nil || strings.Contains(c, "auth") {
		t.Errorf("open: %v\n%s", err, c)
	}
}

// TestMultiGatewayRouting: every request names a known database; the fence
// and the status are the database's own.
func TestMultiGatewayRouting(t *testing.T) {
	var got []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Path+" "+r.Header.Get("Authorization"))
	}))
	defer up.Close()
	st := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"path":"`+r.URL.Path+`"}`)
	}))
	defer st.Close()
	u, _ := url.Parse(up.URL)
	o := multiOpts()
	o.Open = true // the tokens win
	o.StatusURL = st.URL + "/status"
	o.Databases[0].Fence, o.Databases[1].Fence = &Fence{}, &Fence{}
	g := NewGateway(context.Background(), o, u, slog.New(slog.NewTextHandler(io.Discard, nil)))
	do := func(method, path, tok, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	const ta, tra, tb = "0123456789abcdef-a", "0123456789abcdef-ra", "0123456789abcdef-b"

	for _, p := range []string{"/v2/pipeline", "/query", "/c/query", "/_admin/x", "/"} {
		if code, body := do("POST", p, ta, "{}"); code != 404 {
			t.Errorf("%s: want 404, got %d %s", p, code, body)
		}
	}
	if code, _ := do("POST", "/a/query", ta, `{"sql":"insert into t values (1)"}`); code != 200 {
		t.Errorf("a: %d", code)
	}
	if len(got) != 1 || got[0] != "/a/query Bearer "+ta {
		t.Errorf("upstream got %v", got)
	}

	// Status: per database, with that database's token only.
	if code, _ := do("GET", statusPath, ta, ""); code != 404 {
		t.Errorf("status without ?db: %d", code)
	}
	if code, body := do("GET", statusPath+"?db=a", tra, ""); code != 200 || !strings.Contains(body, `"/a/status"`) {
		t.Errorf("status a: %d %s", code, body)
	}
	if code, _ := do("GET", statusPath+"?db=b", ta, ""); code != 401 {
		t.Errorf("status b with a's token: %d", code)
	}
	if code, body := do("GET", configPath, "", ""); code != 200 || !strings.Contains(body, `"databases":["a","b"]`) || !strings.Contains(body, `"mode":"token"`) {
		t.Errorf("config: %d %s", code, body)
	}

	// The fence of a: writes to a refused, b untouched.
	o.Databases[0].Fence.Close(0)
	if code, _ := do("POST", "/a/query", ta, `{"sql":"insert into t values (1)"}`); code != 503 {
		t.Errorf("a fenced write: %d", code)
	}
	if code, _ := do("POST", "/a/query", ta, `{"sql":"select 1"}`); code != 200 {
		t.Errorf("a fenced read: %d", code)
	}
	if code, _ := do("POST", "/b/query", tb, `{"sql":"insert into t values (1)"}`); code != 200 {
		t.Errorf("b write while a is fenced: %d", code)
	}
	// Retired: a refuses reads too; b still serves.
	o.Databases[0].Fence.Retire()
	if code, body := do("POST", "/a/query", ta, `{"sql":"select 1"}`); code != 503 || !strings.Contains(body, "handed over") {
		t.Errorf("a retired read: %d %s", code, body)
	}
	if code, _ := do("POST", "/b/query", tb, `{"sql":"select 1"}`); code != 200 {
		t.Errorf("b read while a is retired: %d", code)
	}
}

func TestMultiGatewayEntra(t *testing.T) {
	f := newFakeEntra(t)
	const client, tenant = "11111111-1111-1111-1111-111111111111", "tenant"
	iss := "https://issuer.test/" + tenant + "/v2.0"
	var gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	o := Options{Entra: &Entra{ClientID: client, TenantID: tenant, Issuer: iss, KeysURL: f.keys.URL}, Databases: []Database{
		{Name: "a", Path: "/d/a/a.db", Token: "int-a-w", ReadToken: "int-a-r"},
		{Name: "b", Path: "/d/b/b.db", Token: "int-b-w", ReadToken: "int-b-r"},
	}}
	g := NewGateway(context.Background(), o, u, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tok := func(r ...string) string {
		return f.token(t, f.key, iss, client, map[string]any{"roles": r, "oid": "o1", "preferred_username": "dev@example.test", "azp": client})
	}
	cases := []struct {
		name, path, bearer string
		code               int
		auth               string
	}{
		{"a writer on a", "/a/query", tok("Database.a.Write"), 200, "Bearer int-a-w"},
		{"a writer on b", "/b/query", tok("Database.a.Write"), 403, ""},
		{"a reader on a", "/a/query", tok("Database.a.Read"), 200, "Bearer int-a-r"},
		{"a writer, b reader, on b", "/b/query", tok("Database.a.Write", "Database.b.Read"), 200, "Bearer int-b-r"},
		{"global writer on b", "/b/query", tok(RoleWrite), 200, "Bearer int-b-w"},
		{"global reader on a", "/a/query", tok(RoleRead), 200, "Bearer int-a-r"},
		{"no role", "/a/query", tok(), 403, ""},
		{"unknown database", "/c/query", tok(RoleWrite), 404, ""},
		{"root path", "/v2/pipeline", tok(RoleWrite), 404, ""},
	}
	for _, c := range cases {
		gotAuth = ""
		r := httptest.NewRequest("POST", c.path, strings.NewReader(`{"sql":"select 1"}`))
		r.Header.Set("Authorization", "Bearer "+c.bearer)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != c.code || gotAuth != c.auth {
			t.Errorf("%s: got %d %s (upstream auth %q), want %d %q", c.name, w.Code, w.Body, gotAuth, c.code, c.auth)
		}
	}
	r := httptest.NewRequest("GET", whoamiPath+"?db=b", nil)
	r.Header.Set("Authorization", "Bearer "+tok("Database.a.Write", "Database.b.Read"))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `"level":"read-only"`) || !strings.Contains(w.Body.String(), `"database":"b"`) {
		t.Errorf("whoami b: %s", w.Body)
	}
}
