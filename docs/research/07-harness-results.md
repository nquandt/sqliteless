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
| **Cold start**, 10 MB (init / first query) | 0.4 s / 0.8 s (was 0.7 / 1.1) | 0.7 s / 1.6 s |
| Cold start, 100 MB | 0.7 s / 1.1 s (was 3.4 / 3.9) | 0.9 s / 2.1 s |
| Cold start, 1 GB | 3.0 s / 3.5 s (was 36.4 / 36.9) | 2.8 s / 4.2 s |
| Local disk after a cold start, 1 GB database | 1.0 GB (was 2.0) | 1.5 GB |
| All rows restored after a clean stop (10 MB, 100 MB, 1 GB) | yes | yes |
| **Chain** A → B (writes more) → C: C has everything | yes | yes |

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
- **Cold start**: about a second up to 100 MB on both tracks, and 3–4 s at
  1 GB, which fits scale to zero. (First numbers for SQLite were 3.9 s and
  36.9 s; see below for what changed.)
- **Disk**: the SQLite track now needs about 1× the database after a cold
  start, plus Litestream's L0 files for the last minute or two of writes
  (`WARDEN_L0_RETENTION`, 1 min by default; Litestream's default is 5).

## SQLite cold start: from 36.9 s to 3.5 s at 1 GB

The first run spent 15 s in Litestream's restore and 21 s in the "prime"
(item 1 above), and left 2× the database on disk. Two changes in
`warden/sqlitetrack`:

1. **Seed instead of snapshot** (`seed.go`). Litestream continues
   incrementally only if its newest local L0 file names a WAL position that
   matches the live WAL (salts and offset). After a restore there is no WAL,
   so its first sync always took a full snapshot: the whole database written
   to a local L0 file and uploaded again. Init now writes a WAL holding one
   commit frame that is an exact copy of page 1 (it changes nothing), with
   fixed salts and a non-zero checkpoint sequence (SQLite then keeps those
   salts and appends after the frame), and installs the replica's own newest
   L0 file with only its WAL fields rewritten to point just past that frame.
   Litestream accepts a position one frame past the header without comparing
   pages. The restore already streamed that L0 file, so it keeps a copy;
   seeding patches its header and file checksum in place. Cost: milliseconds,
   no upload, no extra disk. If anything does not fit (no single-TXID L0, size
   mismatch, old LTX page format), init falls back to the snapshot prime.
2. **Parallel restore** (`restore.go`). Litestream's restore merges the plan
   into one LTX stream, compressing and checksumming every page, then decodes
   it, on one core (9 s for 1 GB even from local files). Warden writes each
   plan file's pages straight into the database file, newest version of a
   page wins (per-page owner under striped locks), with files decoded in
   parallel; each file's checksum is still verified and every page must be
   covered. Byte-identical to Litestream's restore on the 1 GB replica
   (`cmd/restorecheck`), 3.3 s instead of 9.1 s. Litestream's restore stays
   as the fallback.

Tests (`go test ./sqlitetrack/`): SQLite keeps the salts of a one-frame WAL;
restore equality across growth, VACUUM shrink and L1 compaction; a seeded
replica's next write is an incremental L0 file (no snapshot); a third
generation restores intact. The harness `chain` scenario checks the same
across three real replicas.

Litestream 0.5 writes LTX files with the no-checksum flag, so neither restore
can compare the result with a database checksum; both rely on per-file
checksums. Warden checks the database checksum when the files carry one.

## Also fixed in this round

- Postgres: a replica stopped before its first base backup finished handed
  over to an archive with no backup, and the next replica (correctly) refused
  to start empty. The first backup now survives SIGTERM, and a handover makes
  sure a base backup exists before fencing.

## Next work on the SQLite track

- The rollout's 3.1 s gap is one client request that waited behind the gate
  and hit the writer's 3 s timeout; the old replica's quicSQL could fail fast
  instead of queueing during handoff.
- A replica that writes heavily still holds recent L0 files locally (about
  2× while the seed of 1 GB was running); the retention bounds this in time,
  not in bytes.

## Verdict so far

Both tracks meet the core goals: scale to zero, single writer via a Blob
lease, no lost writes on rollouts or clean stops, and about one-second cold
starts for small databases. The SQLite track has the tighter crash window
and the lighter local story (`file:` locally, Hrana in the cloud). The SQLite
track's 1 GB cold start is now 3.5 s, on par with Postgres, with 1× disk.

## Product image re-run

The same SQLite scenarios against the product image (`image/Dockerfile`,
`warden serve` generating the quicSQL config):

| Scenario | Result |
| --- | --- |
| rollout | 747 acked, 0 lost; B ready 1.8 s after start |
| crash | 3 lost (a 46 ms window), recovery 14.8 s (lease expiry) |
| chain | 6000/6000 rows after A → B → C |
| cold start 10 / 100 / 1000 MB | ready 1.2 / 1.6 / 4.7 s; disk 11 / 103 / 1027 MB |

Cold start is 0.4–1.2 s slower than the harness-image run above. The restore
itself (`init_ms` 0.5 / 1.0 / 4.2 s) dominates at 1 GB; run-to-run noise on
this sandbox is of the same order, so this was not chased further.

## Through the gateway

After `warden serve` became a gateway in front of quicSQL (Entra roles, the
explorer), the same image again: rollout 764 acked, 0 lost; crash 2 lost
(24 ms window), recovery 14.8 s; cold start 100 MB ready in 1.5 s.

## Replica sizes

Measured with docker CPU and memory limits standing in for Container Apps
sizes (`RES_MAIN`, `RES_SIDE` in the harness). "Ready" is from replica start
to the first answered query, restore included.

**One container** (`warden serve` with Blob set, the product layout):

| Size | 10 MB | 100 MB | 1 GB | Rollout | Crash |
| --- | --- | --- | --- | --- | --- |
| xsmall, 0.25 vCPU / 0.5 GiB | 1.3 s | 3.3 s | 24.3 s, 262,144/262,144 rows, handover 107 ms | 799 acked, 0 lost | 23 lost (539 ms window), recovery 14.1 s |
| small, 0.5 / 1 GiB | | 1.75 s | | 724 acked, 0 lost | |

**Init + main + sidecar** (the earlier layout, `LAYOUT=sidecar`):

| Size (main + sidecar) | 10 MB | 100 MB | 1 GB |
| --- | --- | --- | --- |
| 0.25 + 0.25 vCPU | 1.6 s | 4.0 s | 24.5 s |
| 0.5 + 0.25 vCPU | 1.2 s | 2.5 s | 20.2 s, **6,000 rows lost** (see below) |

Same total CPU, 100 MB, writes through the server: one container at 0.5 vCPU
seeded in 6.5 s and was ready in 1.75 s; the sidecar layout at 0.25 + 0.25
took 8.4 s and 4.0 s. Sharing the CPU beats fixed slices: the restore, the
server and Litestream are busy at different times. At 0.25 vCPU, seeding
1 GB took 191 s (one writer, Litestream compacting alongside); a small team's
app writes far less than that.

The rollouts' longest pause between acknowledged writes (about 3.1 s, one
5 s client timeout) is the same at 0.25 and 0.5 vCPU: it is the handover
window (lease break, gate, final sync, new replica restore), not CPU.

Crash loss is the writes since the last upload. With Litestream sharing a
quarter vCPU under 50 writes/s that window grew to about half a second (from
tens of milliseconds unthrottled).

**The 6,000-row loss** (sidecar layout, 0.25 vCPU sidecar, 1 GB): at SIGTERM
the sidecar was running a 390 MB L1 compaction. The final upload timed out
after Litestream's fixed 30 s, and the handover returned an error without
recording a position; the next replica restored after the lease expired and
was missing the last acknowledged transaction. Fixed in the handover: it now
stops compaction first, gives the final sync the whole drain budget
(`WARDEN_DRAIN_WAIT` minus 5 s), and records the handover only if Blob has
every local transaction. If it still can't, it keeps the lease and logs an
error instead of handing over a wrong position. With the fix, the 1 GB run
in one container at 0.25 vCPU restored every row.

**Recommendation:** `xsmall` (0.25 vCPU / 0.5 GiB, one container) for small
databases and light write load; it's the template default. Use `small` or
larger for databases near 1 GB (a cold start halves roughly with each size
step) or sustained bulk writes.

## Memory at xsmall, and guarding against OOM

Sampled every second (cgroup `total_rss`, process RSS) at 0.25 vCPU /
512 MiB:

| Activity | Memory that can't be reclaimed |
| --- | --- |
| seeding 1 GB through the server, compaction, handover | 32 MB peak (warden about 45 MB RSS, quicSQL about 18 MB) |
| restore of 1 GB | 32 MB peak |
| one `SELECT *` over 300 MB, quicSQL defaults (64 MiB result cap) | quicSQL 448 MB: one more such query would have been an OOM kill |
| three concurrent `SELECT *`, limits sized to 512 MiB (16 MiB cap) | quicSQL 260 MB peak, no OOM, each result `"truncated": true` |

File cache fills to the limit during big writes and restores and is
reclaimed as needed; it is not the risk. Large results are: quicSQL holds the
whole result and its JSON encoding (about 7x the raw data) in memory, and
`/export` builds the whole database in memory.

What `warden serve` does now, from the container's memory limit:

- quicSQL `max_result_bytes` and `max_request_bytes` at 1/32 of it (16 MiB at
  512 MiB), `max_export_bytes` at 1/8, SQLite `hard_heap_limit` at 1/8,
  `GOMEMLIMIT` at 45% for quicSQL and 15% for warden;
- a watchdog: memory above 90% of the limit for 3 s means hand over and exit.
  Tested with the threshold lowered to 20%: tripped at 219 MB, handed over in
  14 ms, exited with code 1 (not OOM-killed); the next replica took the lease
  at once (22 ms, clean handover) and had every row, including the last one
  written before the trip;
- a database size cap (`SQLITELESS_MAX_DB_SIZE`, PRAGMA `max_page_count`):
  tested at 64 MiB, inserts past it failed with `database or disk is full
  (13)`, and `/_sqliteless/status` reported `critical`.

Rollout at xsmall with all of this on: 803 acked, 0 lost.
