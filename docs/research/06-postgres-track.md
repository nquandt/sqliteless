# A Postgres-compatible track

Research notes, 2026-12-10. Follows `05-cloud-sqlite-server.md`.

Question: instead of SQLite, offer a scale-to-zero, Blob-backed
**Postgres-compatible** SQL, in the spirit of PGlite.

## Rewriting Postgres: no

Postgres is several times larger than SQLite, and Postgres compatibility is a
bigger surface: ORMs, migration tools and drivers read `pg_catalog` and
`information_schema` heavily, depend on Postgres types (arrays, `jsonb`,
`timestamptz`, enums), and use the extended query protocol. Systems that call
themselves Postgres-compatible either **reuse Postgres's own code** (PGlite,
Neon, Yugabyte's query layer) or accept a partial dialect (CockroachDB). Same
conclusion as for SQLite: reuse the engine, own the layers around it.

## Options that reuse real Postgres

| | PGlite (Postgres compiled to WASM) | Native Postgres + WAL-G | Neon, self-hosted |
| --- | --- | --- | --- |
| Engine | real Postgres, single-user mode | real Postgres | real Postgres compute |
| Runs as | a library in Node/Bun (or the browser) | a container | compute + pageserver + safekeepers |
| Network access | `pglite-socket` speaks the Postgres wire protocol; multiple connections are multiplexed and queued (one query at a time) | native | native |
| Persist to Blob | none built in; dump the data dir (`dumpDataDir`) and upload | **WAL-G supports Azure Blob** (`WALG_AZ_PREFIX`): base backups + WAL archive | pageserver can store layers in object storage |
| Durability window | time since the last dump | `archive_timeout` (WAL is shipped per segment; for example 5–60 s) | none (WAL goes to safekeepers) |
| Cold start | load the data dir (like SQLite whole-file) | Postgres start + base backup download + WAL replay | compute starts fast |
| Scale to zero | yes | yes | **no**: pageserver and safekeepers are always on |
| Locally / agents | in-process, no container | a Postgres container | heavy |
| Verdict | great for local/tests; weak as the cloud server | **the realistic Postgres track** | not scale to zero |

## The Postgres track, if we take it

Same shape as the SQLite design. Only the engine and the log shipper change:

```
Container App (min 0, max 1 per shard)
  init:    warden init  → lease, wal-g backup-fetch, recovery to latest WAL
  main:    postgres     → serves clients
  sidecar: warden       → renews lease; on SIGTERM / lost lease:
                          stop writes, pg_switch_wal, wait for archive, release
```

The lease, handoff and rollout logic in `warden` is shared between both tracks.

### What's harder than SQLite

1. **Durability.** WAL is archived per segment (16 MB), forced by
   `archive_timeout`. A short timeout means a shorter loss window but more
   segment uploads (mostly empty, compress well). Streaming WAL to Blob
   continuously needs a receiver process; to research.
2. **Cold start.** Base backup + WAL replay is slower than a SQLite restore.
   Take base backups often so replay stays short. A few GB means tens of
   seconds or more; to measure.
3. **Protocol and scale to zero.** The Postgres wire protocol is TCP. On
   Container Apps, external TCP ingress needs a custom VNet, and scale from
   zero on TCP is unproven. Worse, **app connection pools keep idle
   connections open, so the app never scales to zero** unless pools close idle
   connections. Ways around it: internal access only, or tunnel the wire
   protocol over WebSocket on HTTPS ingress (the pattern Neon's serverless
   driver uses; JS clients only), or an HTTP query API (no standard one).
4. **Memory.** Postgres wants more RAM than SQLite, so each wake costs more and
   the free grant covers fewer wakes.
5. **Write gate.** The SQLite trick (hold a write lock) doesn't carry over.
   Postgres can be fenced by setting `default_transaction_read_only` and
   terminating write sessions, or by stopping it.

### What's better than SQLite

- Full Postgres dialect, types and extensions (for example pgvector).
- **Graduating is trivial:** when a database outgrows scale to zero, `pg_dump`
  into Azure Database for PostgreSQL or any other Postgres. No dialect change.
- Many writers on one database (still one server).
- Local dev and agents can use **PGlite in-process**: no container, same
  Postgres code, the same "it's just a library" story as SQLite.

## Recommendation

Keep both tracks open, sharing `warden`, and let the tests decide:

| Test | SQLite track | Postgres track |
| --- | --- | --- |
| Server | quicSQL (Hrana over HTTP) | postgres + WAL-G |
| Cold start at 100 MB / 1 GB / 3 GB | measure | measure |
| Rollout handoff, no lost writes | test | test |
| Loss window on crash | ~1 s (Litestream) | `archive_timeout` |
| Scales to zero with a real client attached | Hrana over HTTP: yes | test with pools / WebSocket |
| Memory per replica | measure | measure |

If the Postgres numbers are close, its "graduate without a migration" story
may be worth more than SQLite's simplicity. If cold start or the TCP and
connection-pool problems hurt, SQLite wins for scale to zero, and Postgres stays
the destination for databases that outgrow it.
