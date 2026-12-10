// How an app connects to sqliteless. Everything app-specific is in server.mjs;
// this file is the part you'd copy.
//
//   DATABASE_URL    file:kanban.db               in-process SQLite, no server (tests, agents)
//                   http://localhost:7775/app/   docker compose (sqliteless locally)
//                   https://<app>.azurecontainerapps.io/app/
//   DATABASE_TOKEN  bearer token, when sqliteless runs with AUTH=token
//   DATABASE_SCOPE  api://<client id>/.default, when it runs with AUTH=entra:
//                   the token comes from this app's managed identity
//                   (AZURE_CLIENT_ID selects a user-assigned one)
import { createClient } from "@libsql/client";

export function connect(env = process.env) {
  const url = env.DATABASE_URL ?? "file:kanban.db";
  const config = { url, authToken: env.DATABASE_TOKEN || undefined };

  if (env.DATABASE_SCOPE) {
    config.fetch = entraFetch(env.DATABASE_SCOPE);
  }
  return createClient(config);
}

// Adds a fresh Entra access token to every request. @azure/identity caches it
// and refreshes it before it expires (about an hour).
function entraFetch(scope) {
  let credential;
  return async (request) => {
    credential ??= new (await import("@azure/identity")).DefaultAzureCredential();
    const { token } = await credential.getToken(scope);
    const r = new Request(request);
    r.headers.set("authorization", `Bearer ${token}`);
    return fetch(r);
  };
}

// The first request after the database scaled to zero waits for its cold
// start; while a new revision takes over, requests can fail briefly. Retry
// connection errors and 502/503 with backoff.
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
