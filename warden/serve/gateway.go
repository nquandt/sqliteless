package serve

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// The gateway is what listens on the public port. It proxies everything to
// quicSQL on loopback and adds what quicSQL does not have:
//
//   - Entra ID: it validates Microsoft Entra access tokens itself (signature,
//     issuer, audience, expiry) and maps the app roles in the token to
//     quicSQL grants, by swapping the caller's token for an internal one.
//     Easy Auth in front of the app is defence in depth, not trusted.
//   - The database explorer (a static web app) at /_explorer/, when enabled.

const (
	// RoleRead and RoleWrite are the app roles defined on the database's app
	// registration. Write includes read.
	RoleRead  = "Database.Read"
	RoleWrite = "Database.Write"

	explorerPrefix = "/_explorer/"
	configPath     = "/_sqliteless/config"
	whoamiPath     = "/_sqliteless/whoami"
	statusPath     = "/_sqliteless/status"
)

// Entra configures token validation. Issuer and KeysURL default to the
// Microsoft Entra v2 endpoints of TenantID; tests point them elsewhere.
type Entra struct {
	ClientID string
	TenantID string
	Issuer   string
	KeysURL  string
}

func (e *Entra) issuer() string {
	if e.Issuer != "" {
		return e.Issuer
	}
	return "https://login.microsoftonline.com/" + e.TenantID + "/v2.0"
}

func (e *Entra) keysURL() string {
	if e.KeysURL != "" {
		return e.KeysURL
	}
	return "https://login.microsoftonline.com/" + e.TenantID + "/discovery/v2.0/keys"
}

// Principal is a validated caller.
type Principal struct {
	Name  string   `json:"name"`
	ID    string   `json:"id"`
	App   string   `json:"app,omitempty"`
	Roles []string `json:"roles"`
	Level string   `json:"level"` // read-only | read-write | none
}

type claims struct {
	OID               string   `json:"oid"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`
	AZP               string   `json:"azp"`
	AppID             string   `json:"appid"`
	Roles             []string `json:"roles"`
}

// Gateway is the public HTTP handler.
type Gateway struct {
	opts     Options
	upstream *httputil.ReverseProxy
	verifier *oidc.IDTokenVerifier
	explorer http.Handler
	log      *slog.Logger

	// internal quicSQL bearer tokens (Entra mode), random per process
	writeToken, readToken string

	// dbs are the several databases by name (Options.Databases); nil with one.
	dbs map[string]*Database
}

// NewGateway builds the handler. upstream is quicSQL's loopback URL.
func NewGateway(ctx context.Context, o Options, upstream *url.URL, log *slog.Logger) *Gateway {
	g := &Gateway{opts: o, log: log}
	if o.Multi() {
		g.dbs = map[string]*Database{}
		for _, d := range o.Databases {
			g.dbs[d.Name] = &d
			if d.Token != "" || d.ReadToken != "" {
				g.opts.Open = false // a token always means auth (see Config)
			}
		}
	}
	p := httputil.NewSingleHostReverseProxy(upstream)
	p.Transport = upstreamTransport()
	p.FlushInterval = -1 // stream backups and long responses as they come
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if g.fenceFor(r.URL.Path).Closed() { // quicSQL is stopping or gone: no answer was sent yet
			refuse(w, stoppingMsg)
			return
		}
		writeJSONErr(w, http.StatusBadGateway, "database not ready: "+err.Error())
	}
	g.upstream = p
	if o.Entra != nil {
		g.verifier = oidc.NewVerifier(o.Entra.issuer(),
			oidc.NewRemoteKeySet(ctx, o.Entra.keysURL()),
			&oidc.Config{ClientID: o.Entra.ClientID})
	}
	if o.Explorer != nil {
		g.explorer = explorerHandler(o.Explorer)
	}
	return g
}

// upstreamTransport is the proxy's connection pool to quicSQL on loopback.
// http.DefaultTransport keeps only 2 idle connections per host, so under
// concurrent requests most backend connections were thrown away after one
// response; keep enough for a busy replica. Idle connections are closed after
// 60 s, before quicSQL's own 120 s idle timeout, so the proxy does not send a
// request on a connection quicSQL is closing.
func upstreamTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil, // loopback: never through HTTP(S)_PROXY
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// proxy forwards r to quicSQL. Full duplex: by default Go's HTTP/1 server
// drains and closes the request body when the response headers are flushed.
// The proxy flushes them as soon as quicSQL answers (a Hrana cursor commits
// its status line before the batch runs), and at that moment the outbound
// transport may still be reading the same body for its final EOF. It then
// gets "invalid Read on closed Body", treats it as a write error and closes
// the backend connection while the response is streaming: the client sees a
// truncated body ("ReverseProxy read error during body copy: use of closed
// network connection"). Full duplex leaves the body alone until the handler
// returns.
func (g *Gateway) proxy(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).EnableFullDuplex() // HTTP/2 is always full duplex
	g.upstream.ServeHTTP(w, r)
}

// rootPaths are the database endpoints a client reaches when its URL lacks the
// database segment or its trailing slash: libSQL clients resolve "v2/pipeline"
// against "http://host/app" as "/v2/pipeline". One deployment serves one
// database, so these mean that database.
var rootPaths = map[string]bool{
	"/v2": true, "/v3": true, "/v2/pipeline": true, "/v3/pipeline": true,
	"/v2/cursor": true, "/v3/cursor": true, "/query": true,
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.dbs != nil {
		g.serveMulti(w, r)
		return
	}
	if g.opts.Fence.Closed() {
		// The replica is stopping: answer, then close the connection, so the
		// client sends its next request on a new connection, which the
		// gateway answers too, and not on one the stop closes under it.
		w.Header().Set("Connection", "close")
	}
	if rootPaths[r.URL.Path] {
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = "/"+g.opts.DBName+r.URL.Path, ""
	}
	if g.serveOwn(w, r) {
		return
	}

	if g.verifier == nil { // token or open mode: quicSQL decides
		if r.URL.Path == statusPath {
			if !g.opts.Open && !g.tokenOK(r) {
				writeJSONErr(w, http.StatusUnauthorized, "a database token is needed")
				return
			}
			g.serveStatus(w, r)
			return
		}
		if r.URL.Path == whoamiPath {
			writeJSON(w, http.StatusOK, map[string]any{"mode": g.mode()})
			return
		}
		g.forward(w, r)
		return
	}

	p, err := g.authenticate(r)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeJSONErr(w, http.StatusUnauthorized, err.Error())
		g.log.Info("denied", "status", 401, "path", r.URL.Path, "err", err)
		return
	}
	if r.URL.Path == whoamiPath {
		writeJSON(w, http.StatusOK, map[string]any{"mode": g.mode(), "principal": p})
		return
	}
	if r.URL.Path == statusPath && (p.Level == "read-write" || p.Level == "read-only") {
		g.serveStatus(w, r)
		return
	}
	var internal string
	switch p.Level {
	case "read-write":
		internal = g.writeToken
	case "read-only":
		internal = g.readToken
	default:
		writeJSONErr(w, http.StatusForbidden, fmt.Sprintf("%s has no %s or %s role on this database", p.Name, RoleRead, RoleWrite))
		g.log.Info("denied", "status", 403, "path", r.URL.Path, "principal", p.Name, "id", p.ID)
		return
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+internal)
	g.forward(w, r)
}

// serveOwn answers the gateway's own paths (the explorer, its config, and
// quicSQL's /_health), and reports whether r was one.
func (g *Gateway) serveOwn(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.URL.Path == "/_explorer":
		http.Redirect(w, r, explorerPrefix, http.StatusMovedPermanently)
	case strings.HasPrefix(r.URL.Path, explorerPrefix):
		if g.explorer == nil {
			writeJSONErr(w, http.StatusNotFound, "the explorer is turned off (SQLITELESS_EXPLORER=true turns it on)")
			return true
		}
		g.explorer.ServeHTTP(w, r)
	case r.URL.Path == configPath:
		g.serveConfig(w)
	case r.URL.Path == "/_health":
		g.proxy(w, r)
	default:
		return false
	}
	return true
}

// tokenOK reports whether the request carries the read-write or read-only token.
func (g *Gateway) tokenOK(r *http.Request) bool {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return false
	}
	for _, t := range []string{g.opts.Token, g.opts.ReadToken} {
		if t != "" && subtle.ConstantTimeCompare([]byte(raw), []byte(t)) == 1 {
			return true
		}
	}
	return false
}

// serveStatus relays warden's /status (size, disk and memory against their
// limits) from the health port.
func (g *Gateway) serveStatus(w http.ResponseWriter, r *http.Request) {
	g.relayStatus(w, r, g.opts.StatusURL)
}

// relayStatus relays the status at u (default warden's /status).
func (g *Gateway) relayStatus(w http.ResponseWriter, r *http.Request, u string) {
	if u == "" {
		u = "http://127.0.0.1:7790/status"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSONErr(w, http.StatusServiceUnavailable, "status unavailable: "+err.Error())
		return
	}
	defer res.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(res.Body, 1<<20))
}

func (g *Gateway) authenticate(r *http.Request) (*Principal, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return nil, errors.New("missing bearer token")
	}
	tok, err := g.verifier.Verify(r.Context(), raw)
	if err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}
	var c claims
	if err := tok.Claims(&c); err != nil {
		return nil, fmt.Errorf("invalid token claims: %w", err)
	}
	return principalFrom(c), nil
}

func principalFrom(c claims) *Principal {
	p := &Principal{ID: c.OID, Roles: c.Roles, App: c.AZP}
	if p.App == "" {
		p.App = c.AppID
	}
	p.Name = c.PreferredUsername
	if p.Name == "" {
		p.Name = c.Name
	}
	if p.Name == "" {
		p.Name = "app " + p.App
	}
	if p.Roles == nil {
		p.Roles = []string{}
	}
	switch {
	case slices.Contains(c.Roles, RoleWrite):
		p.Level = "read-write"
	case slices.Contains(c.Roles, RoleRead):
		p.Level = "read-only"
	default:
		p.Level = "none"
	}
	return p
}

func (g *Gateway) mode() string {
	switch {
	case g.opts.Entra != nil:
		return "entra"
	case g.opts.Token != "" || (g.dbs != nil && !g.opts.Open):
		return "token"
	default:
		return "open"
	}
}

// serveConfig tells the explorer how to sign in. Nothing here is secret.
func (g *Gateway) serveConfig(w http.ResponseWriter) {
	cfg := map[string]any{"mode": g.mode(), "database": g.opts.DBName}
	if g.dbs != nil {
		cfg["database"] = g.opts.Databases[0].Name
		cfg["databases"] = g.opts.DatabaseList()
	}
	if e := g.opts.Entra; e != nil {
		cfg["clientId"] = e.ClientID
		cfg["tenantId"] = e.TenantID
		cfg["authority"] = strings.TrimSuffix(e.issuer(), "/v2.0")
		cfg["scope"] = "api://" + e.ClientID + "/access_as_user"
	}
	writeJSON(w, http.StatusOK, cfg)
}

func explorerHandler(files fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/_explorer")
		name = strings.TrimPrefix(name, "/")
		if name == "" {
			name = "index.html"
		}
		b, err := fs.ReadFile(files, name)
		if err != nil { // client-side routes fall back to the app
			name = "index.html"
			if b, err = fs.ReadFile(files, name); err != nil {
				http.Error(w, "explorer not built into this image", http.StatusNotFound)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; connect-src 'self' https://login.microsoftonline.com; "+
				"frame-src https://login.microsoftonline.com; img-src 'self' data:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": msg}})
}

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "gw-" + hex.EncodeToString(b)
}

// Run starts quicSQL on loopback and the gateway on o.Listen, and returns
// when quicSQL exits. On ctx cancellation (SIGTERM) the fence closes, quicSQL
// gets SIGTERM, and the gateway keeps serving until it is gone, so in-flight
// requests finish.
func Run(ctx context.Context, o Options, log *slog.Logger) error {
	s, err := Start(ctx, o, log)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Wait()
}

// Server is quicSQL and the gateway in front of it (see Start).
type Server struct {
	ctx    context.Context
	fences []*Fence
	srv    *http.Server
	cmd    *exec.Cmd
	exited chan error
}

// Start starts the gateway on o.Listen and quicSQL on loopback. Wait waits for
// quicSQL; Close stops the gateway.
//
// The gateway outlives quicSQL on purpose. Once the fence is closed it
// answers every request itself if quicSQL cannot (503 with Retry-After), and
// closes each connection after its answer. So a caller that still has work to
// do after quicSQL exits (warden serve hands over, then lets the write gate
// go) keeps answering clients until it calls Close, just before the process
// exits. Closing the listener and the idle keep-alive connections earlier
// made the clients' next requests fail with a reset or a refused connection
// (issue #14).
func Start(ctx context.Context, o Options, log *slog.Logger) (*Server, error) {
	if o.ConfigFile != "" { // your own quicSQL config: no gateway
		return nil, Exec(o)
	}
	public := o.Listen
	o.Listen = o.internalListen()
	if o.Fence == nil {
		o.Fence = &Fence{}
	}
	fences := []*Fence{o.Fence}
	if o.Multi() {
		o.Databases = slices.Clone(o.Databases)
		fences = nil
		for i := range o.Databases {
			d := &o.Databases[i]
			if d.Fence == nil {
				d.Fence = &Fence{}
			}
			fences = append(fences, d.Fence)
			if o.Entra != nil { // the gateway's own tokens for each database
				d.Token, d.ReadToken = randomToken(), randomToken()
			}
		}
	}

	g := NewGateway(context.WithoutCancel(ctx), o, &url.URL{Scheme: "http", Host: o.Listen}, log)
	if o.Entra != nil && !o.Multi() {
		g.writeToken, g.readToken = randomToken(), randomToken()
		o.Token, o.ReadToken = g.writeToken, g.readToken
	}
	cfg, err := Config(o)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(os.TempDir(), "quicsql.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		return nil, err
	}
	bin, args, err := QuicSQL(path)
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", public)
	if err != nil {
		return nil, err
	}
	s := &Server{ctx: ctx, fences: fences, exited: make(chan error, 1),
		srv: &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second}}
	go func() { _ = s.srv.Serve(ln) }()

	s.cmd = &exec.Cmd{Path: bin, Args: args}
	s.cmd.Stdout, s.cmd.Stderr = os.Stdout, os.Stderr
	if lim := LimitsFor(o.MemoryLimit); lim.GoMemLimit > 0 && os.Getenv("GOMEMLIMIT") == "" {
		s.cmd.Env = append(os.Environ(), fmt.Sprintf("GOMEMLIMIT=%d", lim.GoMemLimit))
	}
	if err := s.cmd.Start(); err != nil {
		_ = s.srv.Close()
		return nil, err
	}
	log.Info("serving", "listen", public, "mode", g.mode(), "explorer", o.Explorer != nil, "quicsql", o.Listen,
		"memory_limit", o.MemoryLimit, "max_db_bytes", o.MaxDBBytes)
	go func() { s.exited <- s.cmd.Wait() }()
	return s, nil
}

// Wait returns when quicSQL exits: nil after a stop on purpose (ctx
// cancelled), else the reason. On ctx cancellation it closes the fence, so
// new writes are refused at once (quicSQL's shutdown drain would hold them
// for seconds and then reset the connection), and sends quicSQL SIGTERM. The
// gateway keeps serving. Call Wait once.
func (s *Server) Wait() error {
	var err error
	select {
	case err = <-s.exited:
	case <-s.ctx.Done():
		closeAll(s.fences, time.Second)
		_ = s.cmd.Process.Signal(syscall.SIGTERM)
		err = <-s.exited
	}
	if s.ctx.Err() != nil {
		return nil // stopped on purpose
	}
	return fmt.Errorf("quicsql exited: %v", err)
}

// Close stops the gateway: it stops accepting, closes idle connections, and
// waits up to 5 s for the answers in progress. Call it last, after Wait and
// just before the process exits. A nil *Server does nothing.
func (s *Server) Close() {
	if s == nil {
		return
	}
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.srv.Shutdown(shut)
}
