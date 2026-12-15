# quicSQL in sqliteless: the divergence log

This directory is a copy of quicSQL, the SQL server sqliteless runs behind
its gateway, with the fixes sqliteless needed before upstream had them. It is
not a renamed product: the module path stays `quicsql.net`, and
`warden/go.mod` points at this directory with a `replace`. Everything here is
upstream's code (Apache License 2.0, `LICENSE`, "Copyright 2026 The quicSQL
Authors") unless this log says otherwise.

Upstream: quicsql.net v0.6.0

The goal is to carry as little as possible and to give every change back:
each divergence below is written so it can become an upstream issue or pull
request as it stands, and leaves once a quicSQL release has it.

## Rules

- **Keep upstream's shape.** Fix in place; no renames, no reformatting, no
  sqliteless names in the code. A change that only sqliteless wants (one that
  upstream would not take) says so in its entry.
- **One entry per divergence**, with an ID (D1, D2, …) that never gets reused.
  List every file it changes. An entry stays after it is resolved, with how.
- **Rename before any standalone release.** The copy uses the quicSQL name
  only to say where the code comes from (Apache 2.0 section 6 grants no
  trademark rights). If it is ever published on its own (a module, binary,
  image, docs or releases of its own), it first gets a name of its own.
- **Mark modified files.** Each changed upstream file carries, at the top,
  `// Modified by sqliteless: see SQLITELESS.md (Dn).` (Apache 2.0 section
  4(b) asks that modified files say so.)
- **A test pins it.** Here, next to upstream's tests, or in `warden/`.
- **Check it.** `./upstream-diff.sh` prints the diff against the upstream
  release named above; `./upstream-diff.sh --check` (CI runs it) fails when a
  changed file is missing from this log or lacks the notice.

Files that are sqliteless's own and not part of the diff: `SQLITELESS.md`,
`upstream-diff.sh`.

## Taking a new upstream release

1. Copy the new release over this directory (`go mod download -json
   quicsql.net@<version>` gives its `Dir`), keeping the two files above.
2. Re-apply each open divergence from `./upstream-diff.sh` output of the old
   version, or drop it if the release fixed it (record that in its entry).
3. Update the `Upstream:` line, bump `quicsql.net` in `warden/go.mod` and the
   version in `warden/cmd/warden/quicsql.go`, run `./upstream-diff.sh --check`,
   this module's tests, and `warden/build.sh test ./...`.

## Divergences

### D1: Hrana `affected_row_count` for RETURNING and DDL

- sqliteless: #18. Upstream: not reported yet.
- Files: `engine/classify.go`.
- Defect: `engine.Run` sends a statement with `RETURNING` through
  `Query`, whose `database/sql` rows carry no `sqlite3_changes()`, so
  `affected_row_count` (and the native `rows_affected`) is 0. A statement that
  changes no rows through `Exec` (DDL such as `DROP TABLE`) reports the count
  of the INSERT/UPDATE/DELETE before it, because `sqlite3_changes()` keeps its
  value across other statements. libSQL/sqld report the rows the statement
  changed in both cases. `@libsql/client` then gives `rowsAffected` 0 for
  `INSERT/UPDATE/DELETE … RETURNING`, which an optimistic update reads as a
  conflict.
- Change: on a `*sql.Conn` or `*sql.Tx` (every Hrana stream, every batch),
  `Run` reads `total_changes()` before and after the statement and reports
  `changes()` when it moved, 0 otherwise. Plain reads (`SELECT`, `VALUES`,
  `EXPLAIN`, `PRAGMA` without `RETURNING`) skip the two extra queries. On the
  `*sql.DB` pool (the native `/query` endpoint for a read-write principal)
  the next query may run on another connection, so the driver's count stays.
  A writing CTE without `RETURNING` (`WITH … INSERT`) now reports its count
  too.
- Upstream fix, more direct: expose `sqlite3_changes()` from the gosqlite
  driver (it has `conn.changes()`, unexported) and read it through
  `sql.Conn.Raw` after the rows are closed, or classify with
  `sqlite3_stmt_readonly` as `describe` already does.
- Test: `warden/serve/affected_quicsql_test.go`.

## Known upstream defects, not diverged

Worked around in sqliteless without changing this code. Each is a candidate
for an upstream issue, and for a divergence if the workaround stops being
enough.

- **Hrana `sequence` hides SQLite errors** (sqliteless #11).
  `hErrorFrom` in `httpapi/hrana.go` maps any non-`engine.Error` to
  `internal error`. Workaround: docs and a harness test pin the
  `execute`/`batch` form, which reports the error.
- **Fixed 10 s shutdown drain** (sqliteless #8). `cli/cli.go` has an
  unexported `shutdownGrace = 10 * time.Second` with no option. Workaround:
  the gateway answers 503 once its fence is up.
