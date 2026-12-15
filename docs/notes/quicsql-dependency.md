# quicSQL: keep it pinned, fork it, or build the server into warden

Decision note for issue #12. quicSQL is the SQL server behind the gateway. It
comes from a different maintainer. A product trial found three behaviors whose
cause is in quicSQL (#8, #9, #11). This note says what each way of owning it
costs, and when to change the choice.

Numbers are `wc -l` line counts (comments included) of quicSQL v0.6.0 in the Go
module cache (`go list -m -f '{{.Dir}}' quicsql.net`, from `warden/`), and of
this repository. Test files and `examples/` are counted apart.

## What runs today

- Since #18, quicSQL is a copy in the repository, `quicsql/`, based on
  `quicsql.net v0.6.0`; `warden/go.mod` points at it with a `replace`. See
  "Decision" at the end. Until then `warden/go.mod` pinned `quicsql.net
  v0.6.0` from the module proxy, which lists no newer version
  (`go list -m -versions quicsql.net`).
- The image builds quicSQL into the warden binary: `warden/cmd/warden/quicsql.go`
  (build tag `quicsql`) calls `quicsql.net/cli.Main`, and `warden/build.sh` makes
  that build link. One binary, but not one process: `serve.Run`
  (`warden/serve/gateway.go`) writes a quicSQL YAML config to a temp file, then
  starts `warden quicsql --config <file>` as a child process
  (`serve.QuicSQL`, `warden/serve/serve.go`). The child runs quicSQL's own
  entrypoint, config loader and HTTP listener on `127.0.0.1:7776`. The gateway
  on `:7775` proxies to it.
- On SIGTERM warden signals the child. `cli.Main` then drains for a fixed
  `shutdownGrace = 10 * time.Second` (`cli/cli.go`, an unexported constant with
  no option). This is the 10 s that #8 measured.

## What sqliteless uses from quicSQL

Checked against `warden/serve/serve.go` (the generated config), the gateway,
the explorer, the harness and docs/setup.md.

Used:

- Hrana over HTTP: `/v2|v3/pipeline` and `/v2|v3/cursor` (the gateway's
  `rootPaths`; `@libsql/client` in docs/setup.md).
- The JSON `/query` endpoint (explorer `explorer/src/api.ts`, harness
  `harness/lib.sh`).
- `/backup` (docs/setup.md) and `/export` (its size cap), and `/_health`.
- Bearer-token auth with two principals and read-write / read-only grants.
  With several databases (`SQLITELESS_DATABASES`, #15): several `databases:`
  entries in one process, path routing (`/<db>/…`), two principals per
  database (`app-<name>`, `reader-<name>`) granted on that database only, and
  `max_sessions_per_db` / `max_concurrent_per_db`, which count per database.
- Limits: `max_result_bytes`, `max_request_bytes`, `max_export_bytes`; the
  file backend with `pragmas_preset: recommended`, `hard_heap_limit`,
  `max_page_count`, and the pool settings.
- The extension bundle (`quicsql.net/extensions`, imported in `quicsql.go`).

Not used, or not configured: the control plane (`/_admin`), the meta store's
provisioning and enrollment, session tokens and cookies, keyring and mTLS
auth, the change feed (`/changes`), blob and changeset endpoints, vault
(encrypted) databases, host routing, HTTP/2, HTTP/3
and Unix-socket transports, CORS, rate limits, `/_metrics`. The gateway passes
every `/<db>/…` path through, so the endpoints above are reachable but nothing
in sqliteless depends on them. The session limits of #9 (transaction idle
time and lifetime, statement timeout, sessions and concurrent requests per
database) exist as config keys in quicSQL; #9 writes them into the generated
config.

## Sizes

quicSQL v0.6.0, non-test lines per package (test lines in brackets):

| Package | Lines | Role |
| --- | --- | --- |
| `httpapi` | 2,456 (1,358) | HTTP handler: JSON, Hrana (`hrana*.go`: 821), backup, export, blob |
| `auth` | 1,692 (1,010) | authentication methods |
| `config` | 1,172 (326) | YAML config, defaults, validation |
| `admin` | 1,168 (762) | control plane |
| `backend` | 956 (499) | opening databases, pragmas, authorizers |
| `transport` | 740 (803) | listeners, TLS, HTTP/3 |
| `enroll` | 649 (524) | device enrollment |
| `serverd` | 531 (77) | wires everything; `Run` and `Shutdown` |
| `session` | 513 (201) | Hrana streams (batons, pinned connections) |
| `internal/wire` | 469 (185) | value and error-code encoding |
| `meta`, `registry`, `engine`, `feed`, `secret`, `authz`, `obs`, `provision`, `limits`, `cli`, `httpjson` | 2,778 | the rest of the server |

- Whole module: 15,016 lines, 8,609 test lines.
- What `cli.Main` links (21 packages, `go list -deps quicsql.net/cli`): 13,124.
- What `httpapi` alone needs (13 packages): 7,634.
- The SQLite driver underneath, `gosqlite.org` v0.13.0: 11,356 lines in its
  root package alone. No option here owns it.

sqliteless's side today: `warden/serve` is 674 lines (gateway.go 444,
serve.go 230) plus 380 test lines; `cmd/warden/quicsql.go` 24 and `build.sh`
34.

## The options

### A. Keep quicSQL pinned, solve at the gateway

Owned: the gateway (674 lines) and the build glue (58 lines). Each new quicSQL
behavior that hurts needs a new check in the gateway, a value in the generated
config, or a doc note.

Duties: read each quicSQL release, bump the pin, run the harness. quicSQL is
alpha: nine tags from v0.1.0 (2026-06-05) to v0.6.0 (2026-07-07), and its
CHANGELOG says a 0.x.0 bump may break things. Security fixes arrive only with
a bump (v0.6.0 has a Security section).

Limit: the gateway sees HTTP requests. It cannot see or change what happens
inside a Hrana stream (one pipeline request can hold many statements). The
trial findings are handled this way in the same pull request as this note:

- #8: the gateway answers 503 with `Retry-After` once the fence is up, and
  lets requests of streams with an open transaction through.
- #9: the limits are environment settings that warden writes into the
  generated quicSQL config.
- #11: a doc note and a harness test that pins the errors of `execute` and
  `batch`. The error of `sequence` stays hidden (`hErrorFrom` in
  `httpapi/hrana.go` maps any non-`engine.Error` to `internal error`). This
  defect is worked around only by documentation; the gateway cannot fix it.

### B. Fork quicSQL and pin the fork

Owned: the fork, in principle all 15,016 lines (13,124 that the build links),
plus the same gateway. Small fixes are direct: the `sequence` mapping is a
few lines in `httpapi/hrana.go`; the drain is one constant in `cli/cli.go`.

Duties: merge each quicSQL release into the fork, or stop taking them and own
every security fix alone. quicSQL is developed together with gosqlite (its
AGENTS.md: the `go.mod` replaces resolve gosqlite from a sibling checkout),
so a fork also has to follow gosqlite driver changes. The Apache 2.0 license
asks that modified files carry a note that they were changed (section 4(b)),
and gives no right to the quicSQL name (section 6): the fork needs its own
module path and name.

### C. Build the server into warden as one process

There are two depths. Both need no fork.

**C1. Call `serverd` instead of `cli.Main`.** `serverd.Run(cfg, log)` returns
an `*Instance` with `Shutdown(ctx)`. The caller chooses the context, so the
drain is configurable; `cli.Main` hard-codes it. quicSQL then runs in warden's
process, and the child process goes. What stays: quicSQL's config struct (the
YAML can still be loaded with `config.Load(path)`, which takes only a file
path; its defaults are applied by the unexported `applyDefaults`, so building
the struct in Go means filling defaults by hand), and its own listener
(`transport.Serve`), on loopback or a Unix socket, behind the gateway.
`Instance` does not expose the `http.Handler`. Owned: a few dozen lines in
place of `quicsql.go` and the child-process code in `gateway.go`. Not tried.

**C2. Wire the packages without `serverd`.** The constructors `serverd` uses
are exported: `registry.New`, `session.NewStore`, `limits.New`, `engine.New`,
`httpapi.New`, and `serverd` imports no `internal/` package. warden could copy
the wiring (531 lines in `serverd`, less for the parts it does not use) and
mount `httpapi.Handler` in the gateway directly: no loopback hop, no listener,
no config file. Owned: that wiring, a few hundred lines, and the duty to
follow API changes of these packages on each bump (they are 0.x).

What C does not give without a fork:

- **The Hrana code.** The Hrana request and result types, `runStreamRequest`
  and `hErrorFrom` are unexported in `httpapi`. Changing any Hrana behavior
  (the `sequence` error included) means owning `httpapi` (2,456 lines) or
  writing a Hrana server. Only `internal/wire` is closed to importers
  (469 lines); `engine` re-exports its values.
- **A statement-level fence through exported hooks.** `httpapi` has no
  per-statement hook. SQLite's authorizer, the natural place to refuse a
  write, is taken: quicSQL installs `denyAttachDetach` on every connection
  through `gosqlite.RegisterAutoHook`, and swaps in `denyWrites` on pinned
  read-only streams (`backend/backend.go`). A warden authorizer would replace
  quicSQL's ATTACH guard and be replaced in turn on those streams. A commit
  hook (`Conn.RegisterCommitHook`) is free unless the change feed is on
  (`feed/feed.go` uses it for observed databases); it could turn a commit
  into a rollback while the fence is up. That refuses at commit, not at the
  statement, and how the client sees that error is not checked. So a
  statement-level fence is not available without a fork.
- **Process isolation.** Today quicSQL gets its own `GOMEMLIMIT`
  (`gateway.go`), and a crash of the child does not kill warden. In one
  process, both share one heap and one fate.

## License

- quicSQL: Apache License 2.0 (`LICENSE` in the module, "Copyright 2026 The
  quicSQL Authors"). The module has no NOTICE file. It permits use,
  modification, and distribution in source or binary form, including in a
  fork or inside warden, under these conditions: give recipients a copy of
  the license, mark modified files, keep the copyright and attribution
  notices, and do not use the quicSQL name as a trademark. It includes a
  patent grant that ends for anyone who sues over a patent in the work.
- gosqlite.org v0.13.0: Apache License 2.0 with a NOTICE file. It forks code
  under BSD-3-Clause (`LICENSE.modernc`) and MIT (`LICENSE.mattn`,
  `LICENSE.glebarez`, `LICENSE.ncruces`). A binary that ships it must carry
  that NOTICE and those license texts.
- Observation, true under every option: `image/Dockerfile` copies no license
  or NOTICE file into the published image. Whether the image must, and how,
  is not settled here.

## Recommendation

Stay on **A** for now, and take the cheap part of C: **C1** (run quicSQL
through `serverd.Run` in warden's process, with warden's own shutdown
deadline). It needs no fork and no Hrana code, removes the second process and
the fixed 10 s drain, and keeps the pinned upstream. Measure it in the
harness before it replaces the child process.

Move to **B** (a fork of `httpapi` at least) on the first defect inside a
Hrana stream that affects correctness or data and that the gateway only
passes through: a wrong result, a lost or doubled write, a security issue
without an upstream fix. The `sequence` error (#11) is the existing example of
such a defect; it stays on A only because `execute` and `batch` are a full
workaround. A second defect of that kind, or the need to refuse a write per
statement during the fence, is the trigger.

Move to **C2** when the loopback hop or the config file itself causes a defect,
or when B has happened anyway: once sqliteless owns `httpapi`, wiring it in
directly costs little more.

## Decision (#18): an in-repo copy, kept close to upstream

#18 was the trigger above: Hrana's `affected_row_count` was 0 for any
statement with `RETURNING` and wrong for DDL, a wrong result inside a Hrana
stream that the gateway only passes through. It was not the first such defect
(#8, #11), so sqliteless now carries quicSQL as a copy in `quicsql/`: option B,
in a form that keeps the costs of B small.

- **Same module path.** The copy keeps `quicsql.net`, its code and its tests;
  `warden/go.mod` has `replace quicsql.net => ../quicsql`. Nothing is
  renamed or published as a module of its own, so the quicSQL name is not
  used for a different product, and the diff against upstream is only the
  fixes.
- **A divergence log.** `quicsql/SQLITELESS.md` lists every change from the
  upstream release (D1, D2, …): files, defect, change, test, and its upstream
  status, written so that each can go back to the quicSQL maintainers as an
  issue or pull request. It also lists the upstream defects sqliteless only
  works around (#8, #11). Modified files carry a notice (Apache 2.0 section
  4(b)).
- **Checked in CI.** `quicsql/upstream-diff.sh --check` diffs the copy
  against the upstream release from the module proxy and fails on a changed
  file that the log does not list or that lacks the notice. CI also runs the
  copy's own tests.
- **Taking a release** is a copy over the directory and a re-apply of the
  open divergences; `SQLITELESS.md` has the steps.

D1 is the #18 fix: on a pinned connection or transaction `engine.Run` reads
`total_changes()` around the statement and reports `changes()` when it moved,
0 otherwise, as libSQL/sqld do. `warden/serve/affected_quicsql_test.go` pins
it.
