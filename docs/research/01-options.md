# SQLite on blob storage: a scale-to-zero SQL pattern for Azure

Research notes, 2026-12-10. Status: options only. No implementation chosen yet.

## Goal

The cheapest "SQL" on Azure for small projects that are idle most of the time.
It is the same idea as the OCI-on-blob registry pattern:

- The durable state lives in Blob Storage (cents per GB, no fixed price).
- A thin front runs only when a request comes in, and scales to zero.
- Each project gets its own database, with its own access.

The workload this targets: a few writes a minute at most, bursts of reads at job
or request start, databases from KB to a few hundred MB, and long idle gaps.

It does not target high write concurrency, many writers on one database, or
multi-GB analytic databases.

## The one hard constraint

SQLite needs **one writer** and a **real local file with working locks**.
Everything in Azure that scales to zero gives you an ephemeral local disk, and
the shared disks it offers do not lock correctly:

- **Azure Files over SMB** does not give SQLite the byte-range locks it needs.
  WAL mode fails, and you get `database is locked` or corruption. The common
  fix (`nobrl` mount option) turns locking off; it does not make it safe.
  Container Apps also runs the old and new revision side by side during a
  deploy, so two writers open the same file.
- **Azure Files over NFS** needs a VNet and a premium (SSD) share. The minimum
  provisioned v2 share is 32 GiB, about $3.20 a month. That is a fixed price,
  and the locking story on NFS is still "be careful".
- **Functions Flex Consumption** can only mount Azure Files over SMB.

So every workable design has the same shape: **SQLite runs on the local disk of
one instance, and Blob Storage is the durable copy.** The design choices are
how the bytes move between the two, and how you make sure only one instance
writes at a time.

Single writer is enforced with a **blob lease** (an exclusive lock on a blob,
15–60 s, renewable) or with **ETag conditional writes** (`If-Match` /
`If-None-Match: *`, which fail with 412 when someone else wrote first). Do not
rely on "max replicas = 1" alone: a deploy, a restart or a platform move can
briefly give you two.

## Baseline to beat: Azure's own free SQL

Before building anything, note what is already free. This is the real
competitor.

| Option | Fixed price | Free amount | Catch |
| --- | --- | --- | --- |
| **Azure SQL Database free offer** (serverless GP) | $0 | 100,000 vCore-seconds, 32 GB data, 32 GB backup per database per month; up to 10 free databases per subscription | Auto-pause resume takes seconds to about a minute. On quota hit it pauses until the 1st, or bills you. T-SQL, not SQLite. 10 databases per subscription caps the "one DB per project" model. |
| Cosmos DB free tier | $0 | 1000 RU/s and 25 GB | One per subscription, provisioned (not serverless), NoSQL not SQL. |
| Postgres Flexible Server B1ms | about $12/month compute + storage | none | Always on unless stopped by hand. |
| Table Storage | none | none | Key-value, no SQL. |

If you need 10 or fewer databases and T-SQL is fine, the Azure SQL free offer
is cheaper than anything below, because it costs nothing at all. The rest of
this doc is worth it when you want **SQLite semantics, more than 10 databases,
no monthly quota cliff, or an embedded/edge copy of the same data.**

## The building blocks

### Compute (the "front")

| Host | Scales to zero | Free grant per subscription per month | Notes |
| --- | --- | --- | --- |
| **Container Apps, Consumption** | yes | 180,000 vCPU-s, 360,000 GiB-s, 2M requests | Any container (Bun, Go, Rust, sqld). Real local disk (ephemeral). `maxReplicas: 1` possible. No fixed price for a consumption-only environment. Cold start = image pull + process start, seconds. |
| Container Apps **Express** (preview, 2026) | yes | same grant | Sub-second cold start claimed. No volumes or ephemeral storage at launch, few regions, no SLA. Watch it, do not build on it yet. |
| **Functions Flex Consumption** | yes | 100,000 GB-s, 250,000 executions | Code, not a container. Local temp disk only. Mounts are SMB only. Instance memory 512 MB–4 GB. Has "always ready" but that has no free grant. |
| Container Instances | no (start/stop by API) | none | Per-second billing, but nothing starts it on a request. Starts are slow (tens of seconds). Good for a prune or compaction job, not the front. |
| App Service F1 | no | free tier, 60 CPU-min/day | Always on, shared, tiny. Not a fit. |

Rough rates for the overage (East/Central US, pay as you go, check the
calculator): Container Apps active about $0.000024 per vCPU-s and $0.000003 per
GiB-s, idle vCPU about $0.000003 per vCPU-s. Flex about $0.000026 per GB-s.

**What a wake costs on Container Apps.** After the last request the replica
stays up for the scale-down cooldown (default 300 s) before it goes to zero. At
0.25 vCPU / 0.5 GiB, one wake with the default cooldown is about 75 vCPU-s and
150 GiB-s. The free grant covers about **2,400 wakes a month** before you pay
anything, and a shorter cooldown stretches that further. After the grant, a
wake costs well under a tenth of a cent.

### Storage

Blob Storage Hot LRS: about $0.018–0.02 per GB-month, plus a few cents per
10,000 writes. A 100 MB database with daily snapshots and 2 days of versions
costs well under $0.01 a month in bytes. Write operations are the line to
watch if you ship every commit (see Litestream below).

### Hidden fixed costs to avoid

- **A container registry for the front's image.** ACR Basic is about $5 a
  month, which is more than everything else here. Use a public GHCR or Docker
  Hub image, or the blob-backed registry from the OCI pattern.
- **Log Analytics.** A Container Apps environment can send logs to a workspace
  that bills per GB. Set the log destination to none or Azure Monitor with a
  cap.
- **VNet / private endpoints.** They push you into workload-profile
  environments and NFS. Stay on the public consumption environment with auth
  at the front.

## How SQLite bytes get to and from Blob

Five ways, from simplest to most clever.

### 1. Whole-file snapshot

On cold start, download `db/<project>.sqlite` from Blob. On commit (or on idle,
or on SIGTERM), upload it back with `If-Match: <etag>`.

- Simplest possible. No extra tools.
- Fine up to tens of MB. Every upload sends the whole file.
- Writes between uploads are lost if the instance dies. Upload on every commit
  to close that gap, at the cost of one full upload per write.

### 2. Litestream to Azure Blob (`abs://`)

[Litestream](https://litestream.io/guides/azure) runs next to the app, ships
the WAL to Blob about every second, and restores the database on cold start.
v0.5 stores LTX files and supports Azure Blob natively (Entra ID or key).

- Cold start: `litestream restore` (snapshot + recent LTX), then serve.
- Writes: local speed. Replication is asynchronous, so a crash can lose about
  the last second of acknowledged writes. A front that waits for the LTX upload
  before it answers trades about 20–50 ms per commit for no loss.
- Cost: one blob write per sync interval while writes happen, zero when idle.
- Litestream does not stop a second writer. Pair it with a blob lease.

### 3. Litestream VFS (read-only, straight from Blob)

The [Litestream VFS](https://litestream.io/guides/vfs/) lets any SQLite client
open the replica in Blob **without restoring it**. It fetches pages on demand
and polls for new LTX files.

This is the analog of the registry's signed redirect: a reader with a
read-only SAS can query the database **without waking the front at all**.
Good for dashboards, jobs that read config at start, and fan-out reads. It is
read-only and targets moderate load.

### 4. A SQLite VFS that writes to Blob

- [Cloud Backed SQLite](https://sqlite.org/cloudsqlite) (from the SQLite team):
  `blockcachevfs` stores the database as 4 MB blocks in Azure Blob or GCS, with
  a local block cache. Writers upload changed blocks. The most serious option
  in this group, but it is C, and the block format is its own.
- [sqlite-objs](https://docs.rs/sqlite-objs) (Rust, alpha): page blobs for the
  database, block blobs for the journal, blob leases for locking.

These let a front run with no local restore step, but every cache miss is an
HTTP round trip. Good later for large databases; too much risk for v1.

### 5. A SQLite server (sqld / libSQL) as the front

[libsql-server (sqld)](https://github.com/tursodatabase/libsql) gives you a
Turso-like remote protocol (Hrana over HTTP/WebSocket) and clients in many
languages. Its built-in backup, "bottomless", targets **S3 only**, not Azure
Blob. Turso's own focus has moved to a Rust rewrite (still beta) and sqld gets
fewer releases. You would run sqld in Container Apps with `maxReplicas: 1` and
still need your own restore and lease logic. Worth it only for the wire
protocol.

## Candidate designs

### A. One Container App per project, Litestream, lease (simplest real one)

```
client --HTTPS+token--> Container App (min 0, max 1)
                         ├─ app: bun:sqlite / better-sqlite3 / Go
                         └─ litestream replicate --> Blob: db/<project>/...
                         lease: Blob db/<project>/.lock
```

- Start: take lease, `litestream restore`, open, serve.
- Stop (SIGTERM or idle): checkpoint, final sync, release lease.
- Cost: storage cents; compute inside the free grant for a handful of projects.
- Weak spot: one app per project means many apps; each wakes on its own.

### B. One shared front, many databases (the registry shape)

```
client --HTTPS+token(scope=project)--> front (Container App, min 0)
                                          ├─ opens db/<project> on demand
                                          ├─ lease per database
                                          └─ WAL/LTX shipping per database
readers with SAS ---------------------> Blob (Litestream VFS, no front)
```

- One app, one image, one wake serves every project that is active.
- Token scope by project prefix, like the registry: a write token for
  `acme` can only open `db/acme/*`.
- The front can scale past one replica, because the lease is per database.
  A request for a database another replica holds gets a 409/redirect or waits.
- This is the closest match to the OCI pattern, and the best cost per project.

### C. Functions Flex front, whole-file snapshot

The same as B with Flex instead of Container Apps, and option 1 (whole file)
for storage. Cheapest code to write, cheapest cold start for JS/Python/.NET,
but you give up the sidecar (no Litestream process), so you embed the sync
logic in the function. Only good for small databases.

### D. Embedded client, no front at all

The app itself (a job, a CLI, an edge worker) takes the lease, restores,
writes, uploads, releases. Zero compute cost beyond the app you already run.
Fits "a job at start reads and updates its state". Breaks down when many
clients write the same database at the same time: they queue on the lease.

## Comparison

| | Fixed $/mo | Cold start | SQL dialect | Write durability | Many DBs | Build effort |
| --- | --- | --- | --- | --- | --- | --- |
| Azure SQL free offer | 0 | seconds to ~1 min resume | T-SQL | full | max 10 free | none |
| A. ACA per project + Litestream | 0 | seconds | SQLite | ~1 s loss window (or sync per commit) | one app each | low |
| B. Shared ACA front + Litestream + VFS reads | 0 | seconds; reads: none | SQLite | same | yes | medium |
| C. Flex + whole file | 0 | 1–few s | SQLite | per commit upload | yes | low |
| D. Embedded, lease + snapshot | 0 | restore time only | SQLite | per commit upload | yes | low |
| sqld in ACA | 0 | seconds | SQLite + Hrana protocol | needs own backup to Azure | one app each | medium |
| Azure Files SMB/NFS | 0 / ~3.20+ | — | SQLite | unsafe locks | — | reject |

## Recommendation (to confirm)

Build **B**, in this order:

1. A small core library: lease + restore + sync + checkpoint for one database
   on Blob, with ETag checks on every write. Usable on its own (that is D).
2. Put it behind an HTTP front in Container Apps (consumption, min 0). Accept a
   simple JSON query API first; add a Hrana/libSQL-compatible endpoint later so
   existing libSQL clients work.
3. Storage via Litestream (`abs://`) as a sidecar or library, so readers can
   use the Litestream VFS with a short read-only SAS and never wake the front.
4. Deploy with **Bicep** (native to Azure, no state file to host, which matters
   when the goal is zero fixed cost). Offer Terraform later if wanted.
5. Retention like the registry: snapshot every N hours, keep LTX for 2 days,
   blob soft delete 2 days, lifecycle rule to delete old versions.

Then measure one month against the Azure SQL free offer.

## Decisions for you

1. **Is T-SQL on the Azure SQL free offer acceptable for some projects?** If
   yes, the SQLite path is only for the projects past 10, or those that need
   SQLite.
2. **Runtime for the front:** Bun (`bun:sqlite`, small, fast start), Go
   (`modernc.org/sqlite` or `mattn`, single static binary, smallest image), or
   .NET. Go gives the smallest image and fastest cold start; Bun is the
   quickest to write.
3. **Durability:** async Litestream (fast, ~1 s loss window on crash) or wait
   for the upload before each commit returns (no loss, +20–50 ms per write)?
4. **Wire protocol:** our own small JSON API first, or Hrana from day one for
   libSQL client compatibility?
5. **IaC:** Bicep only, or Bicep plus Terraform?

## To verify before building

- Live prices for East US (the Retail Prices API was not reachable from the
  research machine; figures above are from Microsoft docs, blog posts and
  third-party guides).
- Container Apps minimum `cooldownPeriod` and whether the cooldown time bills
  at the idle or active rate in practice.
- Litestream v0.5 behaviour on SIGTERM inside Container Apps (final sync
  within the termination grace period).
- Flex Consumption minimum for `maximumInstanceCount`.

## Sources

- [Azure SQL Database free offer](https://learn.microsoft.com/azure/azure-sql/database/free-offer) and [FAQ](https://learn.microsoft.com/en-us/azure/azure-sql/database/free-offer-faq)
- [Cosmos DB free tier](https://learn.microsoft.com/azure/cosmos-db/free-tier)
- [Container Apps billing](https://learn.microsoft.com/en-us/azure/container-apps/billing), [idle usage](https://techcommunity.microsoft.com/blog/appsonazureblog/understanding-idle-usage-in-azure-container-apps/4419197), [cold start](https://learn.microsoft.com/azure/container-apps/cold-start), [Express overview](https://learn.microsoft.com/azure/container-apps/express-overview)
- [Functions Flex Consumption](https://learn.microsoft.com/azure/azure-functions/flex-consumption-plan), [cost estimates](https://learn.microsoft.com/en-us/azure/azure-functions/functions-consumption-costs), [file access options](https://learn.microsoft.com/azure/azure-functions/concept-file-access-options)
- [Preventing file locks on Container Apps](https://azureossd.github.io/2024/05/16/Preventing-File-Locks-Azure-Container-Apps), [SQLite on Azure Files SMB](https://dev.to/argha_dev/sqlite-on-azure-files-smb-a-debugging-story-with-a-humbling-ending-1p93)
- [Azure Files billing / provisioned v2](https://learn.microsoft.com/azure/storage/files/understanding-billing)
- [Blob concurrency (ETag, leases)](https://learn.microsoft.com/azure/storage/blobs/concurrency-manage)
- [Litestream Azure guide](https://litestream.io/guides/azure), [Litestream VFS](https://litestream.io/guides/vfs/)
- [Cloud Backed SQLite](https://sqlite.org/cloudsqlite), [sqlite-objs](https://docs.rs/sqlite-objs)
- [libSQL / sqld](https://github.com/tursodatabase/libsql), [Turso on libSQL vs the rewrite](https://docs.turso.tech/libsql)
- [Postgres B1ms price (third party)](https://www.bytebase.com/dbcost/azure-flexible/instance/B1ms/)
