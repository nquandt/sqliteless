# How sqliteless works, in diagrams

GitHub renders these Mermaid diagrams. Setup steps are in [setup.md](setup.md),
reasons in [why.md](why.md).

## 1. You, your projects, and their databases

One sqliteless deployment serves one database. A project uses one or more;
every app replica of a project talks to the same database over HTTPS. On your
laptop the same app code points at the compose stack, or straight at a file.

```mermaid
flowchart LR
  dev(["You / an agent"])

  subgraph laptop["Laptop"]
    direction TB
    code["App code<br/>@libsql/client"]
    file[("file:dev.db<br/>tests, agents")]
    subgraph compose["docker compose"]
      lsql["sqliteless<br/>:7775/app/"]
      azurite[("Azurite<br/>local Blob")]
    end
    code -- "file:" --> file
    code -- "http://localhost:7775/app/" --> lsql
    lsql <--> azurite
  end

  subgraph azure["Azure subscription"]
    direction TB
    subgraph pA["Project A (rg-project-a)"]
      appA["Web app<br/>(any number of replicas)"]
      jobA["Worker / job"]
    end
    subgraph pB["Project B (rg-project-b)"]
      appB["API"]
    end
    subgraph dbs["sqliteless deployments"]
      dbA["ca-shop<br/>/app/"]
      dbA2["ca-shop-analytics<br/>/app/"]
      dbB["ca-blog<br/>/app/"]
    end
    blob[("Blob Storage<br/>one account per deployment")]
    appA -- "HTTPS + token<br/>or managed identity" --> dbA
    jobA --> dbA
    jobA --> dbA2
    appB --> dbB
    dbA & dbA2 & dbB <--> blob
  end

  dev --> code
  dev -- "deploy.sh" --> dbs
```

## 2. What one deployment creates

```mermaid
flowchart TB
  client["Caller"] -->|HTTPS| ingress

  subgraph rg["Resource group"]
    acr["Container Registry<br/>sqliteless image"]
    id["Managed identity id-&lt;name&gt;"]
    logs["Log Analytics"]
    subgraph st["Storage account (shared keys off)"]
      cont[("container sqliteless<br/>db/&lt;name&gt;/app/<br/>Litestream files + lease blob")]
    end
    subgraph cae["Container Apps environment (Consumption)"]
      ingress["Ingress (TLS)<br/>+ Easy Auth if AUTH=entra"]
      subgraph caapp["Container App ca-&lt;name&gt; (0..1 replica)"]
        init["init: restore<br/>warden sqlite-init"]
        main["main: sqlite<br/>quicSQL :7775"]
        side["sidecar: warden<br/>warden sqlite-run"]
        disk[("EmptyDir /data<br/>app.db")]
      end
    end
  end

  ingress --> main
  init --> disk
  main <--> disk
  side <--> disk
  init & side -->|"Blob Data Contributor"| cont
  id -.-> init & side
  acr -->|"AcrPull via identity"| caapp
  caapp -.-> logs
```

## 3. A request after idle (cold start)

```mermaid
sequenceDiagram
  autonumber
  participant C as Your app
  participant I as Ingress
  participant R as restore (init)
  participant Q as sqlite (quicSQL)
  participant W as warden (sidecar)
  participant B as Blob

  Note over I: 0 replicas, nothing running, nothing billed but storage
  C->>I: POST /app/v2/pipeline
  Note over I: request held, replica scheduled
  I->>R: start replica
  R->>B: take lease (break it if a handover is needed)
  R->>B: download Litestream files (parallel)
  R->>R: write app.db, seed Litestream position
  R-->>Q: exit 0, main containers start
  W->>B: keep lease (renew every 2 s)
  Q-->>I: ready
  I->>Q: forward request
  Q-->>C: result
  loop while there are writes
    W->>B: upload changes (about every 1 s)
  end
  Note over I: no requests for the cool-down period
  I->>Q: SIGTERM (all containers)
  W->>W: close gate (block writes)
  W->>B: final upload, release lease
  Note over I: back to 0 replicas, EmptyDir discarded
```

## 4. A new deployment while the old one is serving

```mermaid
sequenceDiagram
  autonumber
  participant A as Old replica (warden)
  participant B as Blob (lease + files)
  participant N as New replica (restore)
  participant C as Your app

  C->>A: writes keep arriving
  N->>B: break lease
  B-->>A: renewal fails: lease broken
  A->>A: close gate (writes wait)
  A->>B: upload last changes
  A->>B: write lease.handoff.json (position)
  A->>B: release lease
  N->>B: acquire lease, read handoff position
  N->>B: restore up to that position
  N-->>C: ingress moves to the new replica
  Note over A: SIGTERM, exits
  Note over C: no acknowledged write lost (0 of 747 in the harness)
```

## 5. When a replica crashes

```mermaid
sequenceDiagram
  participant A as Replica (crashed)
  participant B as Blob
  participant N as Next replica
  A-xA: killed, no handover
  Note over B: lease still held until it expires (15 s)
  N->>B: try lease (fails until expiry)
  N->>B: acquire lease, restore last upload
  Note over N: writes after the last upload (about 1 s) are lost
```

## 6. Where the bytes are

```mermaid
flowchart LR
  subgraph replica["Replica (exists only while active)"]
    db[("app.db + WAL<br/>EmptyDir, ~1x DB size")]
  end
  subgraph blob["Blob (always)"]
    l0["L0: each sync (~1 s)"]
    l1["L1..L3: compacted levels"]
    snap["snapshots"]
    lease["lease blob + handoff.json"]
  end
  db -- "Litestream, while active" --> l0
  l0 -- "compaction" --> l1 --> snap
  snap & l1 & l0 -- "parallel restore on start" --> db
```
