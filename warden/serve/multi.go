package serve

// Several databases in one deployment (SQLITELESS_DATABASES).
//
// One quicSQL process serves every database file, each at /<name>/ (quicSQL
// routes by the first path segment). Each database has its own principals in
// the generated config ("app-<name>", "reader-<name>"), granted on that
// database only, so quicSQL itself refuses a token on another database. The
// gateway adds what is per database on its side: the write fence, the status
// relay, and, in Entra mode, the app roles.

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/nquandt/sqliteless/warden/sysmem"
)

// Database is one of several databases (Options.Databases).
type Database struct {
	Name       string // URL path segment, quicSQL database name, file and blob prefix name
	Path       string // its file, e.g. /data/<name>/<name>.db
	Token      string // read-write bearer token (SQLITELESS_TOKEN_<NAME>)
	ReadToken  string // optional read-only bearer token (SQLITELESS_READ_TOKEN_<NAME>)
	MaxDBBytes int64  // size cap (SQLITELESS_MAX_DB_SIZE_<NAME>; 0: Options.MaxDBBytes)
	Fence      *Fence // this database's write fence (nil: Start makes one)
}

// The environment variables for several databases.
const (
	EnvDatabases = "SQLITELESS_DATABASES" // a,b,c
	EnvToken     = "SQLITELESS_TOKEN"     // + _<NAME> per database
	EnvReadToken = "SQLITELESS_READ_TOKEN"
	EnvMaxDBSize = "SQLITELESS_MAX_DB_SIZE"
)

var dbNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}[a-z0-9]$|^[a-z]$`)

// reservedDBNames are first path segments quicSQL reads as an endpoint, not
// a database (its config.EndpointTokens).
var reservedDBNames = []string{"query", "v2", "v3", "export", "backup", "changeset", "blob", "changes"}

// CheckDatabaseName reports whether name can be one of several databases. The
// name becomes a URL path segment, a file name, a blob prefix and part of an
// environment variable name, so it is strict: lowercase letters, digits and
// -, starting with a letter, at most 32 characters.
func CheckDatabaseName(name string) error {
	if !dbNameRE.MatchString(name) || strings.Contains(name, "--") {
		return fmt.Errorf("database name %q: use lowercase letters, digits and - (not at the end, not twice in a row), start with a letter, at most 32 characters", name)
	}
	if slices.Contains(reservedDBNames, name) {
		return fmt.Errorf("database name %q is reserved (it names an endpoint: %s)", name, strings.Join(reservedDBNames, ", "))
	}
	return nil
}

// EnvFor is the per-database variable: EnvFor("SQLITELESS_TOKEN", "todo-list")
// is SQLITELESS_TOKEN_TODO_LIST.
func EnvFor(base, name string) string {
	return base + "_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// DatabaseNames parses SQLITELESS_DATABASES: names separated by commas.
func DatabaseNames(v string) ([]string, error) {
	var names []string
	for _, n := range strings.Split(v, ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if err := CheckDatabaseName(n); err != nil {
			return nil, fmt.Errorf("%s: %w", EnvDatabases, err)
		}
		if slices.Contains(names, n) {
			return nil, fmt.Errorf("%s: %q is listed twice", EnvDatabases, n)
		}
		names = append(names, n)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%s=%q: name at least one database", EnvDatabases, v)
	}
	return names, nil
}

// DatabasesFromEnv reads each database's token, read-only token and size cap.
// dataDir holds one directory per database: <dataDir>/<name>/<name>.db. Path
// and the rest of the checks are Config's.
func DatabasesFromEnv(names []string, dataDir string, getenv func(string) string) ([]Database, error) {
	dbs := make([]Database, 0, len(names))
	for _, n := range names {
		d := Database{
			Name:      n,
			Path:      dataDir + "/" + n + "/" + n + ".db",
			Token:     getenv(EnvFor(EnvToken, n)),
			ReadToken: getenv(EnvFor(EnvReadToken, n)),
		}
		if v := getenv(EnvFor(EnvMaxDBSize, n)); v != "" {
			size, err := sysmem.ParseSize(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", EnvFor(EnvMaxDBSize, n), err)
			}
			d.MaxDBBytes = size
		}
		dbs = append(dbs, d)
	}
	return dbs, nil
}

// Multi reports whether o serves several databases.
func (o Options) Multi() bool { return len(o.Databases) > 0 }

// DatabaseList is the names of o's databases (one, DBName, without several).
func (o Options) DatabaseList() []string {
	if !o.Multi() {
		return []string{o.DBName}
	}
	names := make([]string, len(o.Databases))
	for i, d := range o.Databases {
		names[i] = d.Name
	}
	return names
}

// checkMulti checks the databases and their tokens.
func checkMulti(o Options) error {
	seen := map[string]bool{}
	tokens := map[string]bool{}
	for _, d := range o.Databases {
		if err := CheckDatabaseName(d.Name); err != nil {
			return err
		}
		if seen[d.Name] {
			return fmt.Errorf("database %q is listed twice", d.Name)
		}
		seen[d.Name] = true
		if d.Path == "" {
			return fmt.Errorf("database %q has no file", d.Name)
		}
		tok, rtok := EnvFor(EnvToken, d.Name), EnvFor(EnvReadToken, d.Name)
		if o.Entra != nil {
			if d.Token == "" || d.ReadToken == "" {
				return fmt.Errorf("database %q: no internal tokens (Entra mode)", d.Name)
			}
		} else if o.Open {
			if d.Token != "" || d.ReadToken != "" {
				return fmt.Errorf("SQLITELESS_OPEN=true serves every database without auth; unset %s and %s", tok, rtok)
			}
			continue
		} else if d.Token == "" {
			return fmt.Errorf("set %s for database %q (or SQLITELESS_OPEN=true for local development)", tok, d.Name)
		}
		if d.ReadToken != "" && d.ReadToken == d.Token {
			return fmt.Errorf("%s must differ from %s", rtok, tok)
		}
		for _, t := range []string{d.Token, d.ReadToken} {
			if t == "" {
				continue
			}
			if len(t) < 16 || strings.HasPrefix(t, "st_") {
				return fmt.Errorf("database %q: tokens must be at least 16 characters and must not start with st_", d.Name)
			}
			if tokens[t] {
				return fmt.Errorf("database %q: each database needs its own tokens (a token is used twice)", d.Name)
			}
			tokens[t] = true
		}
	}
	if len(o.Databases) == 0 {
		return errors.New("no databases")
	}
	return nil
}

// principals names a database's quicSQL principals: "app" and "reader" for
// the one database of a single-database deployment (as always), else
// "app-<name>" and "reader-<name>".
func principals(o Options, db string) (rw, ro string) {
	if !o.Multi() {
		return "app", "reader"
	}
	return "app-" + db, "reader-" + db
}

// RoleFor is a database's own app role with several databases:
// RoleFor("todo", RoleWrite) is "Database.todo.Write". Database.Read and
// Database.Write still apply, to every database.
func RoleFor(db, role string) string {
	return "Database." + db + "." + strings.TrimPrefix(role, "Database.")
}

// levelOn is what roles grant on db.
func levelOn(roles []string, db string) string {
	switch {
	case slices.Contains(roles, RoleWrite), slices.Contains(roles, RoleFor(db, RoleWrite)):
		return "read-write"
	case slices.Contains(roles, RoleRead), slices.Contains(roles, RoleFor(db, RoleRead)):
		return "read-only"
	}
	return "none"
}

// firstSegment is the first non-empty segment of an URL path, as quicSQL
// splits it to find the database.
func firstSegment(p string) string {
	for s := range strings.SplitSeq(p, "/") {
		if s != "" {
			return s
		}
	}
	return ""
}

// fenceFor is the fence of the database r's path names.
func (g *Gateway) fenceFor(path string) *Fence {
	if g.dbs == nil {
		return g.opts.Fence
	}
	if d := g.dbs[firstSegment(path)]; d != nil {
		return d.Fence
	}
	return nil
}

// serveMulti is ServeHTTP with several databases. Every request names its
// database: /<db>/... for the database's endpoints, ?db=<name> for the
// gateway's status and whoami. Anything else is refused here, so in Entra
// mode the gateway's own token for a database is only sent to that database.
func (g *Gateway) serveMulti(w http.ResponseWriter, r *http.Request) {
	if g.serveOwn(w, r) {
		return
	}
	p := r.URL.Path
	own := p == statusPath || p == whoamiPath
	name := firstSegment(p)
	if own {
		name = r.URL.Query().Get("db")
	}
	d := g.dbs[name]
	if d == nil {
		names := strings.Join(g.opts.DatabaseList(), ", ")
		switch {
		case own:
			writeJSONErr(w, http.StatusNotFound, fmt.Sprintf("name the database: %s?db=<name> (one of %s)", p, names))
		case rootPaths[p]:
			writeJSONErr(w, http.StatusNotFound, fmt.Sprintf("this deployment serves several databases: put the database in the URL, /<db>%s (one of %s)", p, names))
		default:
			writeJSONErr(w, http.StatusNotFound, fmt.Sprintf("no database %q here (this deployment serves %s)", name, names))
		}
		return
	}
	if d.Fence.Closed() {
		w.Header().Set("Connection", "close") // see ServeHTTP
	}
	statusURL := g.opts.StatusURL
	if statusURL == "" {
		statusURL = "http://127.0.0.1:7790/status"
	}
	statusURL = strings.TrimSuffix(statusURL, "/status") + "/" + d.Name + "/status"

	if g.verifier == nil { // token or open mode: quicSQL decides
		switch p {
		case statusPath:
			if !g.opts.Open && !d.tokenOK(r) {
				writeJSONErr(w, http.StatusUnauthorized, "a token of database "+d.Name+" is needed")
				return
			}
			g.relayStatus(w, r, statusURL)
		case whoamiPath:
			writeJSON(w, http.StatusOK, map[string]any{"mode": g.mode(), "database": d.Name})
		default:
			g.forward(w, r)
		}
		return
	}

	pr, err := g.authenticate(r)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeJSONErr(w, http.StatusUnauthorized, err.Error())
		g.log.Info("denied", "status", 401, "path", p, "err", err)
		return
	}
	pr.Level = levelOn(pr.Roles, d.Name)
	if p == whoamiPath {
		writeJSON(w, http.StatusOK, map[string]any{"mode": g.mode(), "database": d.Name, "principal": pr})
		return
	}
	var internal string
	switch pr.Level {
	case "read-write":
		internal = d.Token
	case "read-only":
		internal = d.ReadToken
	default:
		writeJSONErr(w, http.StatusForbidden, fmt.Sprintf("%s has no %s or %s role (nor %s or %s)", pr.Name,
			RoleFor(d.Name, RoleRead), RoleFor(d.Name, RoleWrite), RoleRead, RoleWrite))
		g.log.Info("denied", "status", 403, "path", p, "db", d.Name, "principal", pr.Name, "id", pr.ID)
		return
	}
	if p == statusPath {
		g.relayStatus(w, r, statusURL)
		return
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+internal)
	g.forward(w, r)
}

// tokenOK reports whether r carries one of the database's tokens.
func (d *Database) tokenOK(r *http.Request) bool {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return false
	}
	for _, t := range []string{d.Token, d.ReadToken} {
		if t != "" && subtle.ConstantTimeCompare([]byte(raw), []byte(t)) == 1 {
			return true
		}
	}
	return false
}
