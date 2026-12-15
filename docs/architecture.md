# How sqliteless works, in diagrams

GitHub renders these Mermaid diagrams. Setup steps are in [setup.md](setup.md),
reasons in [why.md](why.md).

## 1. You, your projects, and their databases

One sqliteless deployment serves one database, or several
(`SQLITELESS_DATABASES`, each at `/<name>/` with its own tokens, lease and
blob prefix; see [setup.md](setup.md#several-databases-in-one-deployment)).
A project uses one or more; every app replica of a project talks to the same
database over HTTPS. On your
laptop the same app code points at the compose stack, or straight at a file.

```mermaid
flowchart LR
  dev(["You / an agent"])
  team(["Your team<br/>(browser)"])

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
  team -- "/_explorer/<br/>Microsoft sign-in" --> dbA
```

## 2. What one deployment creates

```mermaid
flowchart TB
  client["Caller"] -->|HTTPS| ingress

  subgraph rg["Resource group"]
    id["Managed identity id-&lt;name&gt;"]
    logs["Log Analytics"]
    subgraph st["Storage account (shared keys off)"]
      cont[("container sqliteless<br/>db/&lt;name&gt;/app/<br/>Litestream files + lease blob")]
    end
    subgraph cae["Container Apps environment (Consumption)"]
      ingress["Ingress (TLS)<br/>+ Easy Auth if AUTH=entra"]
      subgraph caapp["Container App ca-&lt;name&gt; (0..1 replica)"]
        main["container sqlite: warden serve<br/>gateway :7775 (Entra roles, /_explorer/)<br/>→ quicSQL 127.0.0.1:7776<br/>restore, lease, Litestream"]
        disk[("EmptyDir /data<br/>app.db")]
      end
    end
  end

  ingress --> main
  main <--> disk
  main -->|"Blob Data Contributor"| cont
  id -.-> main
  caapp -.-> logs
```

## 3. A request after idle (cold start)

```mermaid
sequenceDiagram
  autonumber
  participant C as Your app
  participant I as Ingress
  participant W as warden (in the container)
  participant Q as gateway + quicSQL
  participant B as Blob

  Note over I: 0 replicas, nothing running, nothing billed but storage
  C->>I: POST /app/v2/pipeline
  Note over I: request held, replica scheduled
  I->>W: start replica
  W->>B: take lease (break it if a handover is needed)
  W->>B: download Litestream files (parallel)
  W->>W: write app.db, seed Litestream position
  W->>Q: start the server
  W->>B: keep lease (renew every 2 s)
  W-->>I: ready (/ready)
  I->>Q: forward request
  Q-->>C: result
  loop while there are writes
    W->>B: upload changes (about every 1 s)
  end
  Note over I: no requests for the cool-down period
  I->>W: SIGTERM
  W->>W: close gate (block writes)
  W->>B: final upload, release lease
  W->>Q: stop the server
  Note over I: back to 0 replicas, EmptyDir discarded
```

Before step 4 the platform pulls the image, which is small on purpose: about
17 MB compressed. It holds two static Go binaries, warden (with the explorer
built in) and quicSQL, on a distroless base. At that size the pull is a
fraction of a second. Most of a cold start is spent scheduling the replica and
restoring the database, and the restore grows with the database (see the cold
start numbers in the README). An image in a registry in the app's region
(`deploy.sh` builds into Azure Container Registry by default) pulls fastest.
See [notes/image-size.md](notes/image-size.md).

## 4. A new deployment while the old one is serving

```mermaid
sequenceDiagram
  autonumber
  participant A as Old replica (warden)
  participant B as Blob (lease + files)
  participant N as New replica (warden)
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

## 7. Sign-in and roles (`AUTH=entra`)

People sign in to the explorer with their Microsoft account; apps use their
managed identity. Both end up with the same kind of token, and the app roles
in it decide what they may do.

```mermaid
sequenceDiagram
  autonumber
  participant P as Person (explorer in browser)
  participant A as Your app (managed identity)
  participant E as Microsoft Entra ID
  participant EA as Easy Auth (edge)
  participant G as Gateway (in container)
  participant Q as quicSQL

  P->>G: GET /_explorer/ and /_sqliteless/config (no token needed)
  P->>E: sign in (MSAL, code + PKCE), scope access_as_user
  E-->>P: access token, roles: [Database.Read]
  Note over E: only issued if the person (or their group) has a role
  A->>E: token for api://<id>/.default (managed identity)
  E-->>A: access token, roles: [Database.Write]
  P->>EA: POST /app/query, Bearer token
  EA->>EA: valid signature, tenant, audience? else 401
  EA->>G: forward
  G->>G: validate again, read roles
  alt Database.Write
    G->>Q: internal read-write token
  else Database.Read
    G->>Q: internal read-only token (writes get 403 from quicSQL)
  else no role
    G-->>P: 403
  end
  Q-->>P: result
```

Who gets which role is managed in Entra ID (`deploy.sh` `WRITERS`/`READERS`,
or *Enterprise applications → sqliteless-&lt;name&gt; → Users and groups*):

```mermaid
flowchart LR
  subgraph entra["Entra ID: app registration sqliteless-&lt;name&gt;"]
    rr["Database.Read"]
    rw["Database.Write"]
  end
  g1(["Group: analysts"]) --> rr
  u1(["alice@contoso.com"]) --> rw
  mi1(["Managed identity: web app"]) --> rw
  mi2(["Managed identity: reporting job"]) --> rr
  rr --> lvlr["quicSQL read-only:<br/>select, explorer browse"]
  rw --> lvlw["quicSQL read-write:<br/>insert/update/delete, DDL"]
```
