# Cost estimate: a team kanban board for a month

A rough model, not a quote. Rates are Azure's US East pay-as-you-go list
prices as last published (2025); Microsoft's pricing pages don't show rates
to automated readers, so **check every rate in the
[Azure pricing calculator](https://azure.microsoft.com/pricing/calculator/)
for your region** before you rely on the totals. The formulas are given so
you can redo them.

## The workload

A simple Jira/Linear-style board (the [kanban example](../examples/kanban)):

| Assumption | Value |
| --- | --- |
| Team | 4 people, every working day, about 9:00 to 17:30 |
| Working days | 22 a month |
| Data | a few hundred cards, comments, history: under 10 MB, ~50 MB in Blob with change history |
| Traffic | each person loads the board ~30 times a day and makes ~40 changes: ~17,600 requests and ~3,500 writes a month |
| sqliteless | `minReplicas` 0, the template's default size `xsmall` (one container, 0.25 vCPU, 0.5 GiB) |

**The number that decides the bill is how long the database replica runs.**
Container Apps scales a replica in after a few minutes without requests
(the cool-down, 300 s by default). With four people working through the day
there is nearly always a request within that window, so the replica runs for
the whole working day:

| Scenario | Replica running | How |
| --- | --- | --- |
| **A. Typical** | 9 h × 22 days = **198 h** | someone is on the board through the day |
| B. Light | 5 h × 22 = 110 h | the board is used in bursts (stand-up, end of day) |
| C. Always awake | 720 h | a tab left open that polls every 30 s, nights and weekends |

Scenario C is the trap to avoid: refresh on tab focus, not on a timer (the
example does).

## Rates used

| Item | Rate |
| --- | --- |
| Container Apps, active vCPU | $0.000024 per vCPU-second |
| Container Apps, active memory | $0.000003 per GiB-second |
| Container Apps free grant, per subscription per month | 180,000 vCPU-s, 360,000 GiB-s, 2 M requests |
| Blob Storage, hot LRS | $0.0184 per GB-month; writes and lists $0.05, reads and "other" $0.004 per 10,000 |
| Log Analytics | $2.30 per GB ingested, first 5 GB per month free |
| Container Registry, Basic | about $5.00 per month |
| Azure SQL Database, Basic (5 DTU, 2 GB) | about $4.90 per month |
| Azure SQL Database, serverless General Purpose | about $0.000145 per vCore-second (min 0.5 vCore while running); storage $0.115 per GB-month |
| Azure SQL Database free offer | 100,000 vCore-seconds, 32 GB per database per month |
| PostgreSQL Flexible Server, Burstable B1ms | about $0.017 per hour (~$12.41 for 730 h); storage $0.115 per GB-month, 32 GB minimum |

## sqliteless, scenario A, line by line

| Line | Calculation | Per month |
| --- | --- | --- |
| Compute, vCPU | 198 h × 3600 × 0.25 = 178,200 vCPU-s, under the 180,000 free | $0.00 |
| Compute, memory | 198 h × 3600 × 0.5 = 356,400 GiB-s, under the 360,000 free | $0.00 |
| Requests | ~17,600, under the 2 M free | $0.00 |
| Blob storage | ~0.05 GB × $0.0184 | $0.00 |
| Blob transactions: lease renewals | every 2 s while running: 356,400 (as "other": $0.14; if billed as writes: $1.78) | $0.14 |
| Blob transactions: Litestream | ~9,600 uploads + ~26,000 lists | $0.18 |
| Log Analytics | well under 5 GB | $0.00 |
| **Database total** | | **≈ $0.30** |
| Container Registry (optional) | Basic; $0 if you pull a public image, shared with your app's images otherwise | + $5.00 |

Two things move this a lot:

- **The free grant is per subscription**, shared with every Container App in
  it, including the board itself. Scenario A at `xsmall` uses 99% of it, so
  it's free only if nothing else in the subscription runs. Without the grant
  the compute is $5.35 (about $5.70 with Blob). Counting the board app
  (0.25 vCPU, 0.5 GiB, same hours) together with the database, the pair is
  about $5.60 with the grant.
- **Replica size.** `xsmall` is plenty for a board like this: on the harness
  at 0.25 vCPU it restored 10 MB in 1.3 s and 100 MB in 3.3 s, and rollouts
  lost no writes (see
  [07-harness-results.md](research/07-harness-results.md#replica-sizes)).
  `small` (0.5 vCPU, 1 GiB) doubles the compute: about $6 in scenario A.

**Uploads cost by how continuously you write, not how much.** warden uploads
changes at most once a second (`WARDEN_SYNC_INTERVAL`), and only when
something changed. The board's ~3,500 writes a month are at most ~3,500
uploads: about $0.02. An app that writes every second all day would make
~713,000 uploads in 198 h, about $3.60. Why we keep 1 s, and what the
interval trades, is in
[setup: durability](setup.md#durability-the-upload-interval-and-what-it-costs).

## Comparison

Per month, database only (the app's own hosting is the same in every case).

| Option | A. Typical (198 h) | B. Light (110 h) | C. Always awake | Notes |
| --- | --- | --- | --- | --- |
| **sqliteless `xsmall`** | **$0.30** | $0.20 | $15 | + $5 if a registry is only for this |
| sqliteless `xsmall`, free grant used up elsewhere | $5.70 | $3.20 | $20 | |
| sqliteless `small` (0.5 vCPU, 1 GiB) | $6 | $1 | $34 | |
| **Azure SQL Database Basic** | **$4.90** | $4.90 | $4.90 | flat; 5 DTU and 2 GB caps; always on, no cold start |
| Azure SQL serverless (GP, 0.5 vCore, auto-pause) | $54–58 | $31–35 | $188 (never pauses) | 0.5 vCore × running time incl. the auto-pause delay, + ~$0.60 storage (5 GB) |
| Azure SQL free offer (serverless) | $0, then paused from about day 6, or ~$39–43 overage | paused from about day 11, or ~$16–20 overage | ~$173 overage | 100,000 vCore-s covers ~55 h at 0.5 vCore |
| **PostgreSQL Flexible B1ms** | **$16.09** | $16.09 | $16.09 | $12.41 compute + $3.68 storage; always on |
| PostgreSQL B1ms, stopped outside working hours | ~$7 | ~$6 | n/a | needs a start/stop schedule; a stop lasts at most 7 days |

## What this says

- **For one team using one database all working day, sqliteless and Azure
  SQL Basic are close.** At `xsmall` the board fits inside the free grant (about
  $0.30) if nothing else uses it, and costs about $5.70 if something does;
  SQL Basic is about $4.90 flat, always on, with 5 DTU and a 2 GB cap. Both
  are well under serverless SQL and an always-on Postgres.
- **sqliteless wins when databases are idle most of the time**, which a
  busy kanban board isn't:
  - a database used a few hours a month costs cents (storage and a few blob
    operations), often entirely inside the free grant;
  - **many databases**: per-tenant, per-environment, per-branch preview,
    per-agent sandbox databases cost nothing while idle, where each Azure SQL
    Basic database is another $4.90 (a single Postgres server can host many
    databases, but it's always on);
  - the same SQLite file locally, in tests (`file:`) and in the cloud.
- **The bill is replica-hours.** Avoid pollers, keep the smallest size that
  works, and remember the free grant is shared by the subscription.

## Not counted

Egress (the first 100 GB a month is free), Defender or other security
add-ons, backup retention beyond defaults, reserved-capacity discounts (they
lower SQL and Postgres prices for 1–3 year commitments), and the time to run
each option.
