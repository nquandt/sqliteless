import {
  InteractionRequiredAuthError,
  PublicClientApplication,
  type AccountInfo,
} from "@azure/msal-browser";

// What the gateway tells us at /_sqliteless/config.
export type ServerConfig = {
  mode: "open" | "token" | "entra";
  database: string;
  databases?: string[]; // several databases: the user picks one (database is the pick)
  clientId?: string;
  tenantId?: string;
  authority?: string;
  scope?: string;
};

export type Principal = { name: string; id: string; roles: string[]; level: string };

export type Result = {
  columns: string[];
  rows: unknown[][];
  rows_affected: number;
  last_insert_id: number;
  truncated?: boolean;
};

export class ApiError extends Error {
  constructor(message: string, public status: number) {
    super(message);
  }
}

const TOKEN_KEY = "sqliteless.token";
const REJECTED_KEY = "sqliteless.rejected";
const DB_KEY = "sqliteless.db";

/** True once after the server rejected the stored token. */
export function tokenWasRejected(): boolean {
  const r = sessionStorage.getItem(REJECTED_KEY) === "1";
  sessionStorage.removeItem(REJECTED_KEY);
  return r;
}

/** Session: how to authenticate requests for one database. */
export class Session {
  private msal?: PublicClientApplication;
  account?: AccountInfo;

  constructor(public config: ServerConfig) {}

  static async load(): Promise<Session> {
    const r = await fetch("/_sqliteless/config");
    if (!r.ok) throw new Error(`config: HTTP ${r.status}`);
    const cfg = (await r.json()) as ServerConfig;
    const want = sessionStorage.getItem(DB_KEY);
    if (want && cfg.databases?.includes(want)) cfg.database = want;
    const s = new Session(cfg);
    if (s.config.mode === "entra") await s.initEntra();
    return s;
  }

  private async initEntra() {
    const c = this.config;
    this.msal = new PublicClientApplication({
      auth: {
        clientId: c.clientId!,
        authority: c.authority!,
        redirectUri: `${location.origin}/_explorer/`,
        postLogoutRedirectUri: `${location.origin}/_explorer/`,
      },
      cache: { cacheLocation: "sessionStorage" },
    });
    await this.msal.initialize();
    const res = await this.msal.handleRedirectPromise();
    this.account = res?.account ?? this.msal.getAllAccounts()[0];
    if (this.account) this.msal.setActiveAccount(this.account);
  }

  /** With several databases each has its own token. */
  private get tokenKey(): string {
    return this.config.databases ? `${TOKEN_KEY}.${this.config.database}` : TOKEN_KEY;
  }

  /** The gateway's status and whoami name the database with several. */
  private get dbParam(): string {
    return this.config.databases ? `?db=${encodeURIComponent(this.config.database)}` : "";
  }

  /** Open another of the deployment's databases. */
  switchTo(db: string) {
    sessionStorage.setItem(DB_KEY, db);
    location.reload();
  }

  /** True when the user still has to sign in or enter a token. */
  needsLogin(): boolean {
    if (this.config.mode === "entra") return !this.account;
    if (this.config.mode === "token") return !sessionStorage.getItem(this.tokenKey);
    return false;
  }

  login(token?: string) {
    if (this.config.mode === "token" && token) sessionStorage.setItem(this.tokenKey, token);
    if (this.config.mode === "entra") void this.msal!.loginRedirect({ scopes: [this.config.scope!] });
  }

  logout() {
    sessionStorage.removeItem(this.tokenKey);
    if (this.config.mode === "entra" && this.msal) void this.msal.logoutRedirect({ account: this.account });
    else location.reload();
  }

  private async bearer(): Promise<string | undefined> {
    if (this.config.mode === "token") return sessionStorage.getItem(this.tokenKey) ?? undefined;
    if (this.config.mode !== "entra") return undefined;
    const req = { scopes: [this.config.scope!], account: this.account };
    try {
      return (await this.msal!.acquireTokenSilent(req)).accessToken;
    } catch (e) {
      if (e instanceof InteractionRequiredAuthError) await this.msal!.acquireTokenRedirect(req);
      throw e;
    }
  }

  private async post(path: string, body?: unknown): Promise<unknown> {
    const headers: Record<string, string> = { "content-type": "application/json" };
    const token = await this.bearer();
    if (token) headers.authorization = `Bearer ${token}`;
    const r = await fetch(path, { method: body === undefined ? "GET" : "POST", headers, body: body === undefined ? undefined : JSON.stringify(body) });
    let data: any = null;
    try {
      data = await r.json();
    } catch {
      /* not JSON */
    }
    if (r.status === 401 && this.config.mode === "token") {
      // back to the token form, with a note
      sessionStorage.removeItem(this.tokenKey);
      sessionStorage.setItem(REJECTED_KEY, "1");
      location.reload();
    }
    if (data?.error) throw new ApiError(data.error.message ?? String(data.error), r.status);
    if (!r.ok) throw new ApiError(`HTTP ${r.status}`, r.status);
    return data;
  }

  whoami(): Promise<{ mode: string; principal?: Principal }> {
    return this.post(`/_sqliteless/whoami${this.dbParam}`) as Promise<{ mode: string; principal?: Principal }>;
  }

  /** Size, disk and memory against the replica's limits (warden's /status). */
  status(): Promise<LimitsStatus> {
    return this.post(`/_sqliteless/status${this.dbParam}`) as Promise<LimitsStatus>;
  }

  query(sql: string, args: unknown[] = []): Promise<Result> {
    return this.post(`/${this.config.database}/query`, { sql, args }) as Promise<Result>;
  }
}

export type LimitsStatus = {
  level: "ok" | "warn" | "critical";
  messages?: string[];
  db_bytes: number;
  max_db_bytes?: number;
};

export const ident = (name: string) => `"${name.replaceAll('"', '""')}"`;

export function cell(v: unknown): string {
  if (v === null || v === undefined) return "NULL";
  if (typeof v === "object" && v && "base64" in v) {
    const b = (v as { base64: string }).base64;
    return `<blob ${Math.floor((b.length * 3) / 4)} bytes>`;
  }
  return String(v);
}

export function toCSV(r: Result): string {
  const esc = (s: string) => (/[",\n\r]/.test(s) ? `"${s.replaceAll('"', '""')}"` : s);
  const lines = [r.columns.map(esc).join(",")];
  for (const row of r.rows) lines.push(row.map((v) => (v === null ? "" : esc(cell(v)))).join(","));
  return lines.join("\r\n");
}
