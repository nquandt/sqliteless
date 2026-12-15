// Modified by sqliteless: see SQLITELESS.md (D1).

package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrDenied marks a statement rejected by server policy (not a SQL error).
var ErrDenied = errors.New("statement not permitted by server policy")

// Run picks Query for a row-returning statement and Exec otherwise, so a caller
// with a single statement of unknown shape gets rows for reads (and for
// `... RETURNING ...`) and affected/last-insert for plain writes. It first
// denies ATTACH/DETACH — those reach the host filesystem and bypass the registry
// / single-owner vault invariant. This is the interim default-deny ahead of the
// full per-principal authorizer.
//
// The read/write split is a heuristic — the leading keyword plus a RETURNING
// probe — used on BOTH the native and Hrana execution paths. (Hrana `describe`
// no longer relies on it: it prepares the statement and reports the driver's
// exact sqlite3_stmt_readonly.) Wiring the same exact classification into Run
// is a follow-up. A misclassified writing-CTE without RETURNING still EXECUTES
// correctly (QueryContext runs it); only its rows_affected metadata goes
// unreported.
func (e *Engine) Run(ctx context.Context, q Queryer, s Statement) (*Result, error) {
	switch strings.ToUpper(firstToken(s.SQL)) {
	case "ATTACH", "DETACH":
		// Denied by default; an attach-enabled session (server-admin, dev-only) sets
		// AllowAttach and the connection's permitAttach authorizer does the gating.
		if !s.AllowAttach {
			return nil, fmt.Errorf("%w: ATTACH/DETACH is disabled", ErrDenied)
		}
	}
	if isReadOnly(s.SQL) || hasReturning(s.SQL) {
		switch strings.ToUpper(firstToken(s.SQL)) {
		case "SELECT", "VALUES", "EXPLAIN", "PRAGMA":
			if !hasReturning(s.SQL) {
				return e.Query(ctx, q, s) // changes no rows: RowsAffected stays 0
			}
		}
		before, measured := totalChanges(ctx, q)
		res, err := e.Query(ctx, q, s)
		if err == nil && measured {
			res.RowsAffected = changesSince(ctx, q, before)
		}
		return res, err
	}
	before, measured := totalChanges(ctx, q)
	res, err := e.Exec(ctx, q, s)
	if err == nil && measured {
		res.RowsAffected = changesSince(ctx, q, before)
	}
	return res, err
}

// totalChanges reads sqlite3_total_changes() on q's one connection, before a
// statement runs, so changesSince can tell whether that statement changed rows.
// It measures only on a *sql.Conn or *sql.Tx: on the *sql.DB pool the next
// query may run on another connection, so the caller keeps the driver's count.
func totalChanges(ctx context.Context, q Queryer) (int64, bool) {
	switch q.(type) {
	case *sql.Conn, *sql.Tx:
	default:
		return 0, false
	}
	var n int64
	rows, err := q.QueryContext(ctx, "SELECT total_changes()")
	if err != nil {
		return 0, false
	}
	defer rows.Close()
	if !rows.Next() || rows.Scan(&n) != nil {
		return 0, false
	}
	return n, true
}

// changesSince reports the rows the statement just run changed, as
// sqlite3_changes() after its last step (what libSQL/sqld report): 0 when
// total_changes() did not move, because sqlite3_changes() keeps the count of
// the last INSERT/UPDATE/DELETE across DDL and reads, and a statement with
// RETURNING read through database/sql's Rows never gets a driver Result.
func changesSince(ctx context.Context, q Queryer, before int64) int64 {
	var total, changes int64
	rows, err := q.QueryContext(ctx, "SELECT total_changes(), changes()")
	if err != nil {
		return 0
	}
	defer rows.Close()
	if !rows.Next() || rows.Scan(&total, &changes) != nil || total == before {
		return 0
	}
	return changes
}

// IsReadOnly reports whether a statement only reads (SELECT and friends, and not
// a writing RETURNING). Best-effort heuristic.
func IsReadOnly(sql string) bool { return isReadOnly(sql) && !hasReturning(sql) }

// IsExplain reports whether the statement is an EXPLAIN / EXPLAIN QUERY PLAN,
// for Hrana describe's is_explain. The driver does not expose
// sqlite3_stmt_isexplain; the leading keyword is exact here because EXPLAIN is
// only valid as the first token of a statement.
func IsExplain(sql string) bool { return strings.EqualFold(firstToken(sql), "EXPLAIN") }

func isReadOnly(sql string) bool {
	switch strings.ToUpper(firstToken(sql)) {
	case "SELECT", "WITH", "EXPLAIN", "VALUES", "PRAGMA":
		return true
	default:
		return false
	}
}

var returningRe = regexp.MustCompile(`(?i)\bRETURNING\b`)

// hasReturning reports whether the statement has a RETURNING clause, so an
// INSERT/UPDATE/DELETE … RETURNING routes through Query and its rows survive.
// A false positive from the word appearing inside a string literal only costs
// rows_affected metadata (Query still executes the write) — data-safe.
func hasReturning(sql string) bool { return returningRe.MatchString(sql) }

// bom is the UTF-8 byte-order mark (U+FEFF) some clients prepend; written as
// bytes so no literal BOM appears in this source file.
const bom = "\xef\xbb\xbf"

// firstToken returns the leading keyword, after skipping a UTF-8 BOM and any
// leading whitespace and `--`/`/* */` comments — so a commented or BOM-prefixed
// SELECT is not misread as a write. It stops at whitespace or '(' so "SELECT("
// and "select 1" both yield the keyword.
func firstToken(sql string) string {
	sql = strings.TrimPrefix(sql, bom)
	for {
		sql = strings.TrimLeft(sql, " \t\r\n\f")
		switch {
		case strings.HasPrefix(sql, "--"):
			if i := strings.IndexByte(sql, '\n'); i >= 0 {
				sql = sql[i+1:]
			} else {
				sql = ""
			}
		case strings.HasPrefix(sql, "/*"):
			if i := strings.Index(sql, "*/"); i >= 0 {
				sql = sql[i+2:]
			} else {
				sql = ""
			}
		default:
			i := 0
			for i < len(sql) {
				c := sql[i]
				if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '(' {
					break
				}
				i++
			}
			return sql[:i]
		}
	}
}
