# Transparent offload of large values to Blob Storage

Research notes, 2026-12-10. Follows `03-sidecar-and-size.md`.

Question: can large values move to Blob Storage without the app knowing? The
app keeps writing `INSERT INTO docs(body) VALUES (?)` and reading `SELECT body`,
and the bytes live in Blob.

SQLite has no hook that changes how one column is stored. There are three
places to hook in instead.

## 1. Page level: a VFS that tiers pages to Blob

The VFS sits under SQLite and sees only pages, not values. A tiering VFS keeps
hot pages on local disk and fetches cold pages from Blob when they're read.
Large values are stored on overflow pages, which are rarely read, so they end
up in Blob on their own.

- Fully transparent: every table, every query, every ORM.
- Solves "the database is bigger than the disk" in general, not just blobs.
- Exists: Litestream writable VFS (experimental), Cloud Backed SQLite.
- But: it's in-process (the app loads the VFS), every cold page is a network
  round trip, and it replaces the sidecar's restore model. It's a different
  architecture, not an add-on.

## 2. Column level: rename + view + triggers (recommended)

This is how [sqlite-zstd](https://github.com/phiresky/sqlite-zstd) does
transparent column compression, and the same trick works for offload. One call
sets it up:

```sql
SELECT offload_enable('docs', 'body', 65536);  -- values over 64 KB
```

It does this:

1. Renames `docs` to `_docs_stored`.
2. Creates a view `docs` with the original columns, where
   `body = offload_get(_docs_stored.body)`.
3. Adds `INSTEAD OF INSERT/UPDATE/DELETE` triggers on the view that call
   `offload_put(NEW.body)`. Values over the threshold become a small reference
   (`sqlb:sha256:<hex>`); smaller values stay inline.

The app's SQL doesn't change. It reads and writes `docs` as before.

### Where the bytes go: through the sidecar

The `offload_*` functions come from a small SQLite extension the app loads
(one line in most drivers: `db.loadExtension(...)`). The extension does not
talk to Azure. It talks to `warden` over localhost:

- `offload_put` sends the bytes to warden, which writes them to a local cache
  by digest and returns the reference. Fast, local.
- warden uploads to `blobs/sha256/<hex>` in Blob, **before** it lets Litestream
  ship the transaction that names that digest. warden runs Litestream, so it
  can hold that ordering. After a restore, every reference points to a blob
  that exists.
- `offload_get` asks warden, which serves from the local cache or downloads
  from Blob. Content is named by its hash and never changes, so the cache never
  needs to expire.

The storage credentials stay in the sidecar. Locally, with no sidecar, the
extension stores the values in a directory next to the database file, or just
keeps them inline (threshold = infinite). Same app, same SQL.

### This is the registry pattern again

- Values are content-addressed: `blobs/sha256/<hex>`, written once, deduplicated.
- Writes check the hash before commit.
- Cleanup is mark and sweep: warden scans the reference columns, marks every
  digest in use, and deletes unmarked blobs older than a grace age (for
  example 14 days). The grace age covers rolled-back transactions and
  restores to an older point in time.

### Catches (to test)

- **ORMs and views:** `RETURNING`, `ON CONFLICT` (upsert) and
  `last_insert_rowid()` behave differently, or don't work, on a view with
  INSTEAD OF triggers. Some ORMs depend on these.
- **Schema changes** to an offloaded table go through the extension (disable,
  migrate, enable), not plain `ALTER TABLE`.
- **Reads cost a lookup** on a cache miss. `SELECT *` over many rows with large
  values pulls them all. Same as today, but over the network on a cold cache.
- **The app must load an extension.** Small and local, but it's one step more
  than "just a file". An app that skips it still works; values stay inline.

## 3. App level: a helper library

The app stores a reference itself and calls `put` / `get`. No magic, no
caveats, but every app does the work.

## Recommendation

- Offer **(2) as an optional extension** in a later phase, with compression
  (zstd) as a second mode of the same mechanism, since it also shrinks the
  database without any network.
- Keep **(1)** as the long-term answer for databases bigger than the disk, if
  the Litestream writable VFS matures.
- Neither is needed for v1. Build warden first, then measure how big real
  databases get.
