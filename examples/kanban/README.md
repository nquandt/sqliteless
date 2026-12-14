# Example: a kanban board on sqliteless

A small Node app (no framework): three columns, cards you can add, drag and
delete, and an event log per card. It shows the whole loop:

| Where | Database | Command |
| --- | --- | --- |
| Laptop, nothing else running | `file:kanban.db`, SQLite in-process | `npm install && npm start` |
| Laptop, like the cloud | sqliteless + Azurite in Docker | `docker compose up -d --build` |
| Azure | sqliteless Container App, scale to zero | `./deploy-azure.sh` |

The app code is the same in all three; only `DATABASE_URL` (and a token or a
scope) changes. The part to copy is [db.mjs](db.mjs).

## 1. Just the app

```bash
npm install
```

```bash
npm start
```

Open http://localhost:8080. Data goes to `kanban.db` next to the app.

## 2. With sqliteless locally

```bash
docker compose up -d --build
```

This starts the repository's sqliteless stack (Azurite, restore, sqlite,
warden) plus the board, which connects to `http://sqlite:7775/app/`.

- Board: http://localhost:8080
- The same data in the explorer: http://localhost:7775/_explorer/
- `docker compose down`, then `up` again: the cards are still there, restored
  from (local) Blob the way a new replica restores in Azure.

## 3. In Azure

Deploy sqliteless first (from the repository root), then the board into the
same environment:

```bash
AUTH=entra EXPLORER=true RESOURCE_GROUP=rg-sqliteless LOCATION=eastus ./deploy/azure/deploy.sh
```

```bash
RESOURCE_GROUP=rg-sqliteless ./examples/kanban/deploy-azure.sh
```

The script builds the image with `docker buildx` and pushes it to GitHub
Container Registry as `ghcr.io/nquandt/kanban:<tag>` (set `GHCR_OWNER` to use
another owner). Log in first with a token that can push packages:

```bash
echo "$GHCR_TOKEN" | docker login ghcr.io -u <github-user> --password-stdin
```

Container Apps pulls the image without credentials, so make the `kanban`
package public (Package settings > Change visibility). No Azure Container
Registry is created. If `ca-kanban` already exists from an older version of the
script, the script removes its `azurecr.io` registry entry; the registry itself
is left alone.

The script creates a managed identity `id-kanban`, gives it `Database.Write`
on the database, and runs the board as `ca-kanban` (0.25 vCPU, scale 0 to 3
replicas) with:

```
DATABASE_URL=https://ca-sqliteless.<env>.<region>.azurecontainerapps.io/app/
DATABASE_SCOPE=api://<database app id>/.default
AZURE_CLIENT_ID=<id-kanban client id>
```

With `AUTH=token` instead, pass `SQLITELESS_TOKEN` and it is stored as a
Container App secret. The board itself has no login; add Container Apps
authentication to it before sharing the URL. The script is written but not
yet run against Azure.

Both apps scale to zero. The first request in the morning starts the board,
which starts the database: expect a few seconds. `db.mjs` retries while the
database starts.

## How the app talks to the database

```js
import { createClient } from "@libsql/client";

const db = createClient({
  url: process.env.DATABASE_URL,          // file:..., http://..., https://...
  authToken: process.env.DATABASE_TOKEN,  // token mode
  // Entra mode: fetch hook that adds a managed-identity token (see db.mjs)
});

// One round trip, one transaction:
await db.batch([
  { sql: "update cards set column_id = ? where id = ?", args: [2, id] },
  { sql: "insert into card_events(card_id, kind) values (?, 'moved')", args: [id] },
], "write");
```

Things the example does on purpose:

- **Batches** instead of interactive transactions: each request is one HTTP
  round trip and holds the single writer for milliseconds.
- **Refresh on tab focus, not on a timer.** A board polling every 30 seconds
  in a forgotten tab keeps the database (and the board) running all night,
  which is most of the bill (see [docs/cost-estimate.md](../../docs/cost-estimate.md)).
- **Retry while the database starts** (`withRetry` in `db.mjs`).
- **Schema on start** with `create table if not exists`; use a migration
  tool for anything bigger (Drizzle, Kysely and others work over the libSQL
  client).

## Other languages

Any language can use the JSON API (`POST <url>query`). There is no official
libSQL driver for .NET, so from C# use `HttpClient` (and `Azure.Identity` for
Entra mode):

```csharp
using System.Net.Http.Headers;
using System.Net.Http.Json;
using System.Text.Json;
using Azure.Core;
using Azure.Identity;

var url = Environment.GetEnvironmentVariable("DATABASE_URL")!;   // https://.../app/
var scope = Environment.GetEnvironmentVariable("DATABASE_SCOPE"); // api://<id>/.default
var credential = new DefaultAzureCredential();
var http = new HttpClient { BaseAddress = new Uri(url) };

async Task<JsonElement> Query(string sql, params object?[] args)
{
    var req = new HttpRequestMessage(HttpMethod.Post, "query") { Content = JsonContent.Create(new { sql, args }) };
    if (scope is not null)
    {
        var token = await credential.GetTokenAsync(new TokenRequestContext([scope]));
        req.Headers.Authorization = new AuthenticationHeaderValue("Bearer", token.Token);
    }
    var res = await http.SendAsync(req);
    var body = await res.Content.ReadFromJsonAsync<JsonElement>();
    if (body.TryGetProperty("error", out var err)) throw new Exception(err.GetProperty("message").GetString());
    return body; // { columns: [...], rows: [[...]], rows_affected, last_insert_id }
}

var board = await Query("select title, column_id from cards order by column_id, position");
```

(The C# snippet is a sketch; it isn't built or tested in this repository.)
Batches are `{"statements": [{"sql": ..., "args": [...]}, ...]}` and run in
one transaction.
