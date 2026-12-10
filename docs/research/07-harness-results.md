# Harness results: SQLite track vs Postgres track

Research notes, 2026-12-10. Follows `06-postgres-track.md`. Harness:
`harness/` (see its README). Raw numbers: `harness/results/<track>.jsonl`
(not committed; rerun with `./run.sh <track> all`).

Setup: one Linux VM, Docker, Azurite (HTTPS) standing in for Blob, each
replica = pod (network namespace) + init + main + sidecar sharing a volume.
Lease TTL 15 s, renew every 2 s. Writer: one insert every ~20 ms through a
real client (`@libsql/client` over Hrana, `pg`), 3 s timeout.

## Numbers

| | SQLite (quicSQL + Litestream) | Postgres (17 + WAL-G) |
| --- | --- | --- |
| **Rollout**: acked writes lost | **0** of 851 | **0** of 476 |
| Rollout: takeover (B init → B serving) | 1.9 s | 1.9 s |
| Rollout: longest write gap | 3.1 s (one client timeout) | 1.7 s (12 read-only errors, 1 conn error) |
| **Crash** (SIGKILL): acked writes lost | 2 (22 ms window) | 222 (4.7 s) at `archive_timeout=5`; 40 (0.8 s) at `archive_timeout=1` |
| Crash: recovery (lease expiry + restore) | 14.8 s | 14.7–14.9 s |
| **Cold start**, 10 MB (init / first query) | 0.7 s / 1.1 s | 0.7 s / 1.6 s |
| Cold start, 100 MB | 3.4 s / 3.9 s | 0.9 s / 2.1 s |
| Cold start, 1 GB | 36.4 s / 36.9 s | 2.8 s / 4.2 s |
| Local disk for a 1 GB database | 2.0 GB | 1.5 GB |
| All rows restored after a clean stop (10 MB, 100 MB, 1 GB) | yes | yes |

## What the harness taught us

1. **Litestream must be primed in init.** A replica that restores a database
   and then lets the app write before Litestream has local state skips frames
   ("database behind replica") and loses acked writes on the next handoff.
   `sqlite-init` opens a Store and syncs once before the app starts.
2. **The write fence must outlive the app.** SIGTERM reaches every container
   of a replica at once. With the gate in the sidecar, quicSQL committed a
   queued write after the handoff position (1 lost write per rollout). The
   gate is now a child process that holds `BEGIN IMMEDIATE` until no other
   process has the database open. Result: 0 lost across all rollouts.
3. **Postgres must outlive the sidecar's handoff.** Postgres's fast shutdown
   ran in parallel with the fence and WAL switch, so the handoff failed and
   the lease was never released (B then waited 14 s for it to expire).
   `warden pg-wrap` is the main process: on SIGTERM it waits for the
   sidecar's released marker before it stops Postgres. Handoff on stop: 9 ms;
   B's cold-start init fell from 14 s to 0.7 s.
4. **`pg_switch_wal` with nothing to switch** returns the start of the open
   segment; waiting for that segment hangs until the next timeout. Wait for
   the segment of `lsn - 1`.
5. **The sidecar's network must outlive the app container** (a pod, as in
   Container Apps). Without it the final Litestream upload failed and a clean
   stop lost the last large transactions. Container Apps gives this for free;
   a plain `docker compose` setup does not (use a shared network owner).
6. **Handoff always releases the lease.** A failed fence or archive wait now
   writes a handoff marked `clean:false` and releases, so the next owner does
   not wait out the TTL.

## Reading the numbers

- **Durability**: SQLite's crash window is Litestream's sync interval (here
  ~1 s, observed 22 ms of acked writes). Postgres's window is
  `archive_timeout`: WAL ships per segment, so it is seconds, not
  milliseconds, unless `archive_timeout` is very low (each forced switch
  archives a 16 MB segment, mostly empty; lz4 shrinks it). Neither track
  loses anything on a rollout or a clean stop.
- **Crash recovery is the lease TTL.** Both tracks take ~15 s after a
  SIGKILL because the new owner waits for the 15 s lease to expire. A
  shorter TTL trades renewal traffic and false losses for faster recovery.
- **Cold start**: below ~100 MB both tracks are about a second, which fits
  scale to zero. At 1 GB the Postgres track wins clearly: WAL-G fetches one
  base backup in parallel (2.8 s), while the SQLite track spends 15 s in
  Litestream's restore and **21 s priming**, because Litestream writes and
  uploads a fresh 1 GB snapshot when it opens a restored database.
- **Disk**: the SQLite track needs about 2× the database (Litestream keeps
  local LTX files next to the database).

## Next work on the SQLite track

- Cut the prime: seed Litestream's local position from the restored LTX
  files instead of letting it snapshot and re-upload the whole database.
  This is the largest cold-start cost at 1 GB.
- Prune Litestream's local LTX files more aggressively to bring disk use
  closer to 1×.
- The rollout's 3.1 s gap is one client request that waited behind the gate
  and hit the writer's 3 s timeout; the old replica's quicSQL could fail fast
  instead of queueing during handoff.

## Verdict so far

Both tracks meet the core goals: scale to zero, single writer via a Blob
lease, no lost writes on rollouts or clean stops, and about one-second cold
starts for small databases. The SQLite track has the tighter crash window
and the lighter local story (`file:` locally, Hrana in the cloud). The
Postgres track restores large databases much faster today. The SQLite
track's 1 GB cold start is mostly the prime, which we can fix.
