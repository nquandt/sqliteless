package serve

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The write fence makes a handover fail fast. Once the tracker starts to hand
// over (or the server is told to stop), the gateway answers each new request
// that may write with 503 and Retry-After at once, before it reaches quicSQL.
// Without it such a write waits behind the closed write gate until quicSQL's
// shutdown drain ends, about 10 s, and then fails with a reset connection.
//
// What still passes:
//
//   - Reads. A request is a read when every statement in it is one by its
//     leading keyword (SELECT, VALUES, EXPLAIN, a WITH with no INSERT, UPDATE,
//     DELETE or REPLACE, a PRAGMA with no argument, and BEGIN, COMMIT,
//     ROLLBACK, END, SAVEPOINT, RELEASE). Anything else counts as a write.
//   - Every request on a Hrana stream that is already open (a request with a
//     baton). Such a stream may hold an open transaction, and that transaction
//     must be able to commit. The gateway cannot tell whether it does: the
//     baton is opaque and rotates on each request, and a Hrana response says
//     nothing about the transaction unless the client asked (get_autocommit).
//     So it lets every open stream through. A write on an open stream with no
//     transaction then waits behind the gate as before; @libsql/client keeps
//     a stream open only for an interactive transaction, so its plain writes
//     are refused at once.
const (
	fenceRetryAfter = "2" // seconds; a new writer takes a few seconds to start
	fenceMsg        = "this replica is handing over: writes are refused, retry (another replica takes over)"
	handedOverMsg   = "this database was handed over to another replica: retry (the other replica serves it)"
	stoppingMsg     = "this replica is stopping: the database did not answer, retry (another replica takes over)"
)

// Fence is the gateway's write fence. The zero value is open. A nil *Fence is
// never closed.
type Fence struct {
	retired  atomic.Bool // handed over for good: every request is refused
	closed   atomic.Bool
	inflight atomic.Int64 // requests let through to a write-capable endpoint while open
}

// Close closes the fence, then waits up to wait for the requests let through
// before it to finish (or to reach SQLite), so none of them meets the closed
// write gate on its way in. Closing again does not wait again.
func (f *Fence) Close(wait time.Duration) {
	if f == nil || f.closed.Swap(true) {
		return
	}
	for end := time.Now().Add(wait); f.inflight.Load() > 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
}

// Retire closes the fence for good, for a database another replica now owns
// while this one keeps serving others (several databases): from then on the
// gateway refuses every request to it, reads too, since its copy is stale.
func (f *Fence) Retire() {
	if f == nil {
		return
	}
	f.retired.Store(true)
	f.closed.Store(true)
}

// Retired reports whether the fence was retired.
func (f *Fence) Retired() bool { return f != nil && f.retired.Load() }

// closeAll closes fences at once, each waiting up to wait.
func closeAll(fences []*Fence, wait time.Duration) {
	var wg sync.WaitGroup
	for _, f := range fences {
		wg.Add(1)
		go func() { defer wg.Done(); f.Close(wait) }()
	}
	wg.Wait()
}

// Closed reports whether the fence is up.
func (f *Fence) Closed() bool { return f != nil && f.closed.Load() }

// forward proxies r to quicSQL, unless the fence is up and r may write.
func (g *Gateway) forward(w http.ResponseWriter, r *http.Request) {
	f := g.fenceFor(r.URL.Path)
	if f.Retired() {
		refuse(w, handedOverMsg)
		return
	}
	ep := endpointOf(r.URL.Path)
	if f == nil || r.Method != http.MethodPost || ep == "" {
		g.proxy(w, r)
		return
	}
	// Count first, then look: Close sets the flag and then waits for the count,
	// so a request either sees the fence or is waited for.
	f.inflight.Add(1)
	if !f.closed.Load() {
		defer f.inflight.Add(-1)
		g.proxy(w, r)
		return
	}
	f.inflight.Add(-1)

	if ep == "write" {
		refuse(w, fenceMsg)
		return
	}
	// Read the body to classify it, within quicSQL's own request cap.
	max := g.maxRequestBytes()
	body, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		writeJSONErr(w, http.StatusBadRequest, "read request body: "+err.Error())
		return
	}
	if int64(len(body)) > max {
		writeJSONErr(w, http.StatusRequestEntityTooLarge, "request body exceeds the maximum allowed size")
		return
	}
	if !fencedAllows(ep, body) {
		refuse(w, fenceMsg)
		return
	}
	r = r.Clone(r.Context())
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r.TransferEncoding = nil
	g.proxy(w, r)
}

func refuse(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", fenceRetryAfter)
	writeJSONErr(w, http.StatusServiceUnavailable, msg)
}

// maxRequestBytes is quicSQL's request-body cap (its default with no memory limit).
func (g *Gateway) maxRequestBytes() int64 {
	if n := LimitsFor(g.opts.MemoryLimit).MaxRequestBytes; n > 0 {
		return n
	}
	return 8 << 20
}

// endpointOf names the kind of a database endpoint: "pipeline", "cursor",
// "query" (bodies to classify), "write" (always writes), or "" (never writes,
// or not a database endpoint).
func endpointOf(p string) string {
	switch {
	case strings.HasSuffix(p, "/v2/pipeline"), strings.HasSuffix(p, "/v3/pipeline"):
		return "pipeline"
	case strings.HasSuffix(p, "/v2/cursor"), strings.HasSuffix(p, "/v3/cursor"):
		return "cursor"
	case strings.HasSuffix(p, "/query"):
		return "query"
	case strings.HasSuffix(p, "/changeset/apply"), strings.HasSuffix(p, "/blob/provision"),
		strings.HasSuffix(p, "/blob/create"), strings.HasSuffix(p, "/blob/write"),
		strings.HasSuffix(p, "/blob/delete"):
		return "write"
	}
	return ""
}

type hranaStmt struct {
	SQL   *string `json:"sql"`
	SQLID *int32  `json:"sql_id"`
}

type hranaBatch struct {
	Steps []struct {
		Stmt hranaStmt `json:"stmt"`
	} `json:"steps"`
}

// fencedAllows reports whether a request body may pass the closed fence: it
// continues an open stream, or it only reads. A body that does not parse
// passes, so quicSQL gives its usual answer.
func fencedAllows(ep string, body []byte) bool {
	switch ep {
	case "pipeline":
		var req struct {
			Baton    *string `json:"baton"`
			Requests []struct {
				Type  string      `json:"type"`
				Stmt  *hranaStmt  `json:"stmt"`
				Batch *hranaBatch `json:"batch"`
				SQL   *string     `json:"sql"`
				SQLID *int32      `json:"sql_id"`
			} `json:"requests"`
		}
		if json.Unmarshal(body, &req) != nil {
			return true
		}
		if req.Baton != nil && *req.Baton != "" {
			return true
		}
		stored := map[int32]string{} // store_sql earlier in the same request
		for _, sr := range req.Requests {
			switch sr.Type {
			case "execute":
				if sr.Stmt == nil || !stmtReads(*sr.Stmt, stored) {
					return false
				}
			case "batch":
				if !batchReads(sr.Batch, stored) {
					return false
				}
			case "sequence":
				if !stmtReads(hranaStmt{SQL: sr.SQL, SQLID: sr.SQLID}, stored) {
					return false
				}
			case "store_sql":
				if sr.SQL != nil && sr.SQLID != nil {
					stored[*sr.SQLID] = *sr.SQL
				}
			case "describe", "close_sql", "get_autocommit", "close":
			default: // session_start, session_changeset, and anything new
				return false
			}
		}
		return true
	case "cursor":
		var req struct {
			Baton *string     `json:"baton"`
			Batch *hranaBatch `json:"batch"`
		}
		if json.Unmarshal(body, &req) != nil {
			return true
		}
		if req.Baton != nil && *req.Baton != "" {
			return true
		}
		return batchReads(req.Batch, nil)
	case "query":
		var req struct {
			SQL        string `json:"sql"`
			Statements []struct {
				SQL string `json:"sql"`
			} `json:"statements"`
		}
		if json.Unmarshal(body, &req) != nil {
			return true
		}
		if req.SQL != "" && !readOnlySQL(req.SQL) {
			return false
		}
		for _, s := range req.Statements {
			if !readOnlySQL(s.SQL) {
				return false
			}
		}
		return true
	}
	return true
}

func batchReads(b *hranaBatch, stored map[int32]string) bool {
	if b == nil {
		return true
	}
	for _, s := range b.Steps {
		if !stmtReads(s.Stmt, stored) {
			return false
		}
	}
	return true
}

func stmtReads(s hranaStmt, stored map[int32]string) bool {
	switch {
	case s.SQL != nil:
		return readOnlySQL(*s.SQL)
	case s.SQLID != nil:
		sql, ok := stored[*s.SQLID]
		return ok && readOnlySQL(sql)
	}
	return true // no SQL: quicSQL refuses it
}

// readOnlySQL reports whether every statement in sql only reads, by its
// leading keywords. Unknown statements count as writes.
func readOnlySQL(sql string) bool {
	for _, st := range splitSQL(sql) {
		if !stmtReadOnly(st) {
			return false
		}
	}
	return true
}

// sqlStmt is one statement's words (upper case, outside strings and
// comments) and whether it has '=' or '(' outside them.
type sqlStmt struct {
	words  []string
	assign bool
}

func stmtReadOnly(s sqlStmt) bool {
	if len(s.words) == 0 {
		return true
	}
	has := func(ws ...string) bool {
		for _, w := range s.words {
			for _, x := range ws {
				if w == x {
					return true
				}
			}
		}
		return false
	}
	switch s.words[0] {
	case "SELECT", "VALUES", "EXPLAIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE":
		return true
	case "WITH":
		return !has("INSERT", "UPDATE", "DELETE", "REPLACE")
	case "BEGIN": // BEGIN IMMEDIATE / EXCLUSIVE take the write lock at once
		return !has("IMMEDIATE", "EXCLUSIVE")
	case "PRAGMA": // PRAGMA x = v and PRAGMA x(v) may set
		return !s.assign
	}
	return false
}

// splitSQL splits sql into statements at ';', skipping strings, quoted
// identifiers and comments.
func splitSQL(sql string) []sqlStmt {
	var out []sqlStmt
	cur := sqlStmt{}
	flush := func() {
		if len(cur.words) > 0 || cur.assign {
			out = append(out, cur)
		}
		cur = sqlStmt{}
	}
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				i = len(sql)
			} else {
				i += end + 4
			}
		case c == '\'' || c == '"' || c == '`' || c == '[':
			closeCh := c
			if c == '[' {
				closeCh = ']'
			}
			i++
			for i < len(sql) {
				if sql[i] == closeCh {
					if closeCh != ']' && i+1 < len(sql) && sql[i+1] == closeCh { // doubled quote
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
			if c == '"' || c == '`' || c == '[' {
				cur.words = append(cur.words, "\x00ident") // a name, not a keyword
			}
		case c == ';':
			flush()
			i++
		case c == '=' || c == '(':
			cur.assign = true
			i++
		case isWordByte(c):
			j := i
			for j < len(sql) && isWordByte(sql[j]) {
				j++
			}
			cur.words = append(cur.words, strings.ToUpper(sql[i:j]))
			i = j
		default:
			i++
		}
	}
	flush()
	return out
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}
