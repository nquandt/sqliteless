// Package serve starts quicSQL for one database from a few environment
// variables, so the same image runs locally and in Container Apps without a
// config file to mount.
//
// The generated config has one database, an HTTP listener (Hrana and JSON),
// and bearer-token principals: "app" (read-write) and, optionally, "reader"
// (read-only). Tokens are stored as SHA-256 hashes, as quicSQL expects.
package serve

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// Options describe the server.
type Options struct {
	DBName     string // URL path segment and quicSQL database name, e.g. "app"
	DBPath     string // /data/app.db, restored by the init container
	Listen     string // 0.0.0.0:7775
	Token      string // read-write bearer token ("app")
	ReadToken  string // optional read-only bearer token ("reader")
	Open       bool   // allow starting with no token (no auth): local development, or behind Easy Auth
	ConfigFile string // a full quicSQL config to use instead of generating one (no gateway)

	Entra          *Entra // validate Entra tokens and map app roles (replaces Token/ReadToken)
	Explorer       fs.FS  // serve the database explorer at /_explorer/ (nil: off)
	InternalListen string // quicSQL's loopback address behind the gateway (127.0.0.1:7776)
}

func (o Options) internalListen() string {
	if o.InternalListen != "" {
		return o.InternalListen
	}
	return "127.0.0.1:7776"
}

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// Config renders the quicSQL YAML for o.
func Config(o Options) (string, error) {
	if !nameRE.MatchString(o.DBName) {
		return "", fmt.Errorf("database name %q: use lowercase letters, digits, - and _", o.DBName)
	}
	if o.Entra != nil && (o.Entra.ClientID == "" || o.Entra.TenantID == "") {
		return "", errors.New("Entra mode needs SQLITELESS_ENTRA_CLIENT_ID and SQLITELESS_ENTRA_TENANT_ID")
	}
	if o.Token == "" && !o.Open {
		return "", errors.New("set SQLITELESS_TOKEN (or SQLITELESS_OPEN=true for local development)")
	}
	if o.Token != "" {
		o.Open = false // a token always means auth
	} else if o.ReadToken != "" {
		return "", errors.New("SQLITELESS_READ_TOKEN needs SQLITELESS_TOKEN too")
	}
	if o.ReadToken != "" && o.ReadToken == o.Token {
		return "", errors.New("SQLITELESS_READ_TOKEN must differ from SQLITELESS_TOKEN")
	}
	for _, t := range []string{o.Token, o.ReadToken} {
		if t != "" && (len(t) < 16 || strings.HasPrefix(t, "st_")) {
			return "", errors.New("tokens must be at least 16 characters and must not start with st_")
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "server:\n  data_dir: %s\n", q(filepath.Dir(o.DBPath)))
	if o.Open {
		fmt.Fprintf(&b, "listeners:\n  - {name: h1, transport: h1, address: %s}\n", q(o.Listen))
	} else {
		fmt.Fprintf(&b, "listeners:\n  - {name: h1, transport: h1, address: %s, auth: [bearer]}\n", q(o.Listen))
		b.WriteString("auth:\n  principals:\n")
		fmt.Fprintf(&b, "    - {name: app, methods: [{bearer: {token_hash: %s}}]}\n", q(hash(o.Token)))
		if o.ReadToken != "" {
			fmt.Fprintf(&b, "    - {name: reader, methods: [{bearer: {token_hash: %s}}]}\n", q(hash(o.ReadToken)))
		}
	}
	b.WriteString("databases:\n")
	fmt.Fprintf(&b, "  - name: %s\n    backend: file\n    path: %s\n", o.DBName, q(o.DBPath))
	// rw: never create an empty file; the init container restores it first.
	b.WriteString("    mode: rw\n    pragmas_preset: recommended\n")
	b.WriteString("    pool: {max_open: 8, tx_lock: immediate, busy_timeout: 20s}\n")
	if !o.Open {
		b.WriteString("    grants:\n      - {principal: app, level: read-write}\n")
		if o.ReadToken != "" {
			b.WriteString("      - {principal: reader, level: read-only}\n")
		}
	}
	return b.String(), nil
}

// Exec writes the config and replaces this process with quicSQL, so quicSQL
// receives the container's signals itself.
func Exec(o Options) error {
	path := o.ConfigFile
	if path == "" {
		cfg, err := Config(o)
		if err != nil {
			return err
		}
		path = filepath.Join(os.TempDir(), "quicsql.yaml")
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			return err
		}
	}
	bin, err := exec.LookPath("quicsql")
	if err != nil {
		return err
	}
	return syscall.Exec(bin, []string{"quicsql", "--config", path}, os.Environ())
}

func hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// q quotes a YAML scalar.
func q(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
