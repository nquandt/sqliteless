# Connecting an app to sqliteless

Configuration, the same in every language:

| Variable | Local (Docker) | Azure |
| --- | --- | --- |
| `DATABASE_URL` | `http://localhost:7775/<db>/` from the host, `http://sqlite:7775/<db>/` from another compose service | `https://<app>.<region>.azurecontainerapps.io/<db>/` (printed by deploy.sh) |
| `DATABASE_TOKEN` | not set (no auth locally) | the token deploy.sh printed (keep it secret) |

Rules for every client:

- **Schema at startup**: `create table if not exists ...`, `create index if not
  exists ...`, or the project's migration tool pointed at the same URL.
- **Retries**: retry connection errors and HTTP 502/503 with backoff, with a
  30 s request timeout. In Azure the first request after idle waits for a cold
  start (a few seconds), and a rollout makes requests fail briefly: from the
  start of a handover, writes get 503 with `Retry-After` at once (never run,
  safe to resend), reads and open transactions still pass.
- **Placeholders**: `?` with an args array. The JSON API takes positional
  arguments only; `@libsql/client` also takes named ones.
- **Big results** are capped (`"truncated": true` in the JSON API): page with
  `limit`/`offset`.
- **`@libsql/client`: use `execute` and `batch`, not `executeMultiple`.**
  quicSQL hides the SQLite error of an `executeMultiple` (Hrana `sequence`) as
  `internal error` with no code. `execute` and `batch` return the real message
  and code, so a re-runnable schema setup can ignore "duplicate column name"
  and fail on anything else.
- Each JSON-API call is one statement in its own transaction. For multi-statement
  transactions use a libSQL client (`@libsql/client`: `batch`, `transaction`), or
  write it as one statement (`insert ... returning`, `update ... where`).

## JavaScript / TypeScript: `@libsql/client` (tested)

```bash
npm install @libsql/client
```

```js
// db.js
import { createClient } from "@libsql/client";

export const db = createClient({
  url: process.env.DATABASE_URL ?? "http://localhost:7775/todo/",
  authToken: process.env.DATABASE_TOKEN || undefined,
});

// Cold starts and rollouts: retry transient failures.
export async function withRetry(fn, { attempts = 8, delayMs = 500 } = {}) {
  for (let i = 1; ; i++) {
    try {
      return await fn();
    } catch (e) {
      const msg = String(e?.message ?? e);
      const transient = /fetch failed|ECONNREFUSED|ECONNRESET|socket|502|503|504|not ready/i.test(msg);
      if (!transient || i >= attempts) throw e;
      await new Promise((r) => setTimeout(r, delayMs * 2 ** (i - 1)));
    }
  }
}

export async function migrate() {
  await withRetry(() => db.batch([
    `create table if not exists todos (
       id integer primary key,
       title text not null,
       done integer not null default 0,
       created_at text not null default (datetime('now')))`,
  ], "write"));
}
```

```js
const { rows } = await withRetry(() => db.execute("select * from todos order by id"));
await withRetry(() => db.execute({ sql: "insert into todos(title) values (?)", args: [title] }));
```

No Docker yet? `DATABASE_URL=file:local.db` makes `@libsql/client` use a local
SQLite file with the same API; switch the URL to sqliteless later.

In Entra mode (Azure, `AUTH=entra`) pass a `fetch` that adds a managed-identity
token instead of `authToken`: see `examples/kanban/db.mjs` in the repository.

## Python: JSON API, standard library only (tested)

```python
# db.py
import json, os, time, urllib.error, urllib.request

URL = os.environ.get("DATABASE_URL", "http://localhost:7775/todo/").rstrip("/") + "/"
TOKEN = os.environ.get("DATABASE_TOKEN")


class DatabaseError(Exception):
    pass


def query(sql, args=(), attempts=8):
    """Run one statement. Returns a list of dicts for SELECTs; for writes,
    {"rows_affected": n, "last_insert_id": id}."""
    body = json.dumps({"sql": sql, "args": list(args)}).encode()
    headers = {"Content-Type": "application/json"}
    if TOKEN:
        headers["Authorization"] = f"Bearer {TOKEN}"
    for i in range(1, attempts + 1):
        req = urllib.request.Request(URL + "query", data=body, headers=headers, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=30) as r:
                res = json.load(r)
            break
        except urllib.error.HTTPError as e:
            if e.code in (502, 503) and i < attempts:  # cold start or handover
                time.sleep(min(0.5 * 2 ** (i - 1), 5))
                continue
            try:
                raise DatabaseError(json.load(e)["error"]["message"]) from None
            except (ValueError, KeyError):
                raise DatabaseError(f"HTTP {e.code}") from None
        except (urllib.error.URLError, TimeoutError):
            if i == attempts:
                raise
            time.sleep(min(0.5 * 2 ** (i - 1), 5))
    if "error" in res:
        raise DatabaseError(res["error"]["message"])
    if res["columns"]:
        return [dict(zip(res["columns"], row)) for row in res["rows"]]
    return {"rows_affected": res["rows_affected"], "last_insert_id": res["last_insert_id"]}
```

```python
from db import query
query("create table if not exists todos(id integer primary key, title text not null, done integer not null default 0)")
query("insert into todos(title) values (?)", [title])          # {"rows_affected": 1, "last_insert_id": 7}
todos = query("select id, title, done from todos order by id")  # [{"id": 7, "title": "...", "done": 0}]
```

## C# / .NET: JSON API with HttpClient (tested, .NET 8)

```csharp
// Db.cs
using System.Net;
using System.Net.Http.Headers;
using System.Net.Http.Json;
using System.Text.Json;

// sqliteless's JSON API: POST <DATABASE_URL>query {"sql": "...", "args": [...]}.
public sealed class Db
{
    private readonly HttpClient _http;

    public Db(HttpClient http, string url, string? token = null)
    {
        _http = http;
        _http.BaseAddress = new Uri(url.TrimEnd('/') + "/");
        _http.Timeout = TimeSpan.FromSeconds(30);
        if (!string.IsNullOrEmpty(token))
            _http.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Bearer", token);
    }

    public sealed record Result(string[] Columns, JsonElement[][] Rows, long RowsAffected, long LastInsertId, bool Truncated);

    private sealed record Wire(string[]? columns, JsonElement[][]? rows, long rows_affected, long last_insert_id, bool truncated, WireError? error);
    private sealed record WireError(string message);

    /// Runs one statement with ? placeholders; retries cold starts (502/503).
    public async Task<Result> QueryAsync(string sql, params object?[] args)
    {
        for (var i = 1; ; i++)
        {
            try
            {
                using var res = await _http.PostAsJsonAsync("query", new { sql, args });
                if (res.StatusCode is HttpStatusCode.BadGateway or HttpStatusCode.ServiceUnavailable && i < 8)
                {
                    await Task.Delay(Math.Min(500 * (1 << (i - 1)), 5000));
                    continue;
                }
                var w = await res.Content.ReadFromJsonAsync<Wire>()
                        ?? throw new InvalidOperationException($"HTTP {(int)res.StatusCode}");
                if (w.error is not null) throw new InvalidOperationException(w.error.message);
                return new Result(w.columns ?? [], w.rows ?? [], w.rows_affected, w.last_insert_id, w.truncated);
            }
            catch (HttpRequestException) when (i < 8)
            {
                await Task.Delay(Math.Min(500 * (1 << (i - 1)), 5000));
            }
        }
    }
}
```

```csharp
// Program.cs (or register Db as a singleton with a named HttpClient)
var db = new Db(new HttpClient(),
    Environment.GetEnvironmentVariable("DATABASE_URL") ?? "http://localhost:7775/todo/",
    Environment.GetEnvironmentVariable("DATABASE_TOKEN"));
await db.QueryAsync("create table if not exists todos(id integer primary key, title text not null, done integer not null default 0)");
var r = await db.QueryAsync("insert into todos(title) values (?)", title);   // r.LastInsertId
var all = await db.QueryAsync("select id, title, done from todos order by id");
foreach (var row in all.Rows) Console.WriteLine($"{row[0].GetInt64()} {row[1].GetString()}");
```

## Go: JSON API with net/http (tested)

```go
// db.go
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// DB talks to sqliteless's JSON API: POST <DATABASE_URL>query.
type DB struct {
	URL   string // http://localhost:7775/todo/
	Token string // DATABASE_TOKEN in Azure (token mode); empty locally
	HTTP  *http.Client
}

func Open() *DB {
	u := os.Getenv("DATABASE_URL")
	if u == "" {
		u = "http://localhost:7775/todo/"
	}
	return &DB{URL: strings.TrimSuffix(u, "/") + "/", Token: os.Getenv("DATABASE_TOKEN"),
		HTTP: &http.Client{Timeout: 30 * time.Second}}
}

type Result struct {
	Columns      []string `json:"columns"`
	Rows         [][]any  `json:"rows"`
	RowsAffected int64    `json:"rows_affected"`
	LastInsertID int64    `json:"last_insert_id"`
	Truncated    bool     `json:"truncated"`
	Error        *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Query runs one statement with ? placeholders, retrying cold starts (502/503).
func (db *DB) Query(ctx context.Context, sql string, args ...any) (*Result, error) {
	if args == nil {
		args = []any{}
	}
	body, _ := json.Marshal(map[string]any{"sql": sql, "args": args})
	var lastErr error
	for i, wait := 0, 500*time.Millisecond; i < 8; i, wait = i+1, min(wait*2, 5*time.Second) {
		if i > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
		req, _ := http.NewRequestWithContext(ctx, "POST", db.URL+"query", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if db.Token != "" {
			req.Header.Set("Authorization", "Bearer "+db.Token)
		}
		res, err := db.HTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		var r Result
		err = json.NewDecoder(res.Body).Decode(&r)
		res.Body.Close()
		if res.StatusCode == 502 || res.StatusCode == 503 {
			lastErr = fmt.Errorf("HTTP %d", res.StatusCode)
			continue
		}
		if r.Error != nil {
			return nil, errors.New(r.Error.Message)
		}
		if err != nil || res.StatusCode != 200 {
			return nil, fmt.Errorf("HTTP %d: %v", res.StatusCode, err)
		}
		return &r, nil
	}
	return nil, lastErr
}
```

```go
db := Open()
_, err := db.Query(ctx, "create table if not exists todos(id integer primary key, title text not null, done integer not null default 0)")
r, err := db.Query(ctx, "insert into todos(title) values (?)", title) // r.LastInsertID
r, err = db.Query(ctx, "select id, title, done from todos order by id")
// r.Rows is [][]any from JSON: integers arrive as float64.
```

## Any other language: the JSON API

```http
POST <DATABASE_URL>query
Content-Type: application/json
Authorization: Bearer <DATABASE_TOKEN>        (Azure token mode only)

{"sql": "insert into todos(title) values (?)", "args": ["buy milk"]}
```

Success:

```json
{"columns": ["id", "title"], "rows": [[1, "buy milk"]], "rows_affected": 0, "last_insert_id": 0}
```

For writes `columns` is empty and `rows_affected` / `last_insert_id` are set.
A result cut at the size cap adds `"truncated": true`. Errors:

```json
{"error": {"message": "SQL logic error: no such table: nope (1)", "code": 1}}
```

BLOBs come back as `{"base64": "..."}`.

Other libSQL SDKs (Python `libsql`, Go, Rust) speak the same Hrana protocol
over HTTP and may work with `DATABASE_URL`, but only `@libsql/client` is tested;
the JSON helpers above are the safe default.
