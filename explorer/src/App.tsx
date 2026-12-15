import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ApiError, cell, ident, toCSV, tokenWasRejected, type LimitsStatus, type Principal, type Result, Session } from "./api";

type SchemaItem = { type: "table" | "view"; name: string; sql: string };
type Tab = { kind: "query"; id: string } | { kind: "table"; id: string; name: string; view: boolean };

const PAGE = 100;
const HISTORY_KEY = "sqliteless.history";

export default function App() {
  const [session, setSession] = useState<Session>();
  const [fatal, setFatal] = useState<string>();

  useEffect(() => {
    Session.load().then(setSession, (e) => setFatal(String(e)));
  }, []);

  if (fatal) return <Centered><h2>Can't reach the database</h2><p className="err">{fatal}</p></Centered>;
  if (!session) return <Centered><p className="muted">Loading…</p></Centered>;
  if (session.needsLogin()) return <Login session={session} />;
  return <Explorer session={session} />;
}

function Centered({ children }: { children: React.ReactNode }) {
  return <div className="centered"><div className="card">{children}</div></div>;
}

function Login({ session }: { session: Session }) {
  const [token, setToken] = useState("");
  const [rejected] = useState(tokenWasRejected);
  const db = session.config.database;
  if (session.config.mode === "entra")
    return (
      <Centered>
        <Logo />
        <DbName session={session} as="h2" />
        <p className="muted">
          Sign in with your Microsoft Entra account. You need the Database.Read or Database.Write role
          {session.config.databases ? ` (or Database.${db}.Read or Database.${db}.Write)` : ""} on this database.
        </p>
        <button className="primary" onClick={() => session.login()}>Sign in with Microsoft</button>
      </Centered>
    );
  return (
    <Centered>
      <Logo />
      <DbName session={session} as="h2" />
      <form onSubmit={(e) => { e.preventDefault(); session.login(token); location.reload(); }}>
        <p className="muted">This database uses bearer tokens. The token stays in this browser tab only.</p>
        {rejected && <p className="err">That token was rejected.</p>}
        <input type="password" autoFocus placeholder="Token" value={token} onChange={(e) => setToken(e.target.value)} />
        <button className="primary" disabled={token.length < 16}>Connect</button>
      </form>
    </Centered>
  );
}

/** The database's name; with several, a picker. */
function DbName({ session, as: As }: { session: Session; as: "h2" | "strong" }) {
  const { database, databases } = session.config;
  if (!databases || databases.length < 2) return <As>{database}</As>;
  return (
    <As>
      <select aria-label="Database" value={database} onChange={(e) => session.switchTo(e.target.value)}>
        {databases.map((d) => <option key={d} value={d}>{d}</option>)}
      </select>
    </As>
  );
}

function Logo() {
  return <img src="/_explorer/icon.svg" width={40} height={40} alt="" />;
}

function Explorer({ session }: { session: Session }) {
  const [schema, setSchema] = useState<SchemaItem[]>([]);
  const [schemaErr, setSchemaErr] = useState<string>();
  const [filter, setFilter] = useState("");
  const [me, setMe] = useState<Principal>();
  const [limits, setLimits] = useState<LimitsStatus>();
  const [tabs, setTabs] = useState<Tab[]>([{ kind: "query", id: "q1" }]);
  const [active, setActive] = useState("q1");
  const db = session.config.database;

  const loadSchema = useCallback(() => {
    session
      .query("select type, name, sql from sqlite_schema where type in ('table','view') and name not like 'sqlite\\_%' escape '\\' and name not like '\\_litestream\\_%' escape '\\' order by type, name")
      .then((r) => { setSchema(r.rows.map(([type, name, sql]) => ({ type, name, sql }) as SchemaItem)); setSchemaErr(undefined); })
      .catch((e) => setSchemaErr(String(e.message ?? e)));
  }, [session]);

  useEffect(() => {
    loadSchema();
    session.whoami().then((w) => setMe(w.principal), () => {});
    const check = () => session.status().then(setLimits, () => {});
    check();
    const t = setInterval(check, 60_000);
    return () => clearInterval(t);
  }, [session, loadSchema]);

  const open = (item: SchemaItem) => {
    const id = `t:${item.name}`;
    setTabs((t) => (t.some((x) => x.id === id) ? t : [...t, { kind: "table", id, name: item.name, view: item.type === "view" }]));
    setActive(id);
  };
  const newQuery = () => {
    const id = `q${Date.now()}`;
    setTabs((t) => [...t, { kind: "query", id }]);
    setActive(id);
  };
  const close = (id: string) => {
    setTabs((t) => {
      const rest = t.filter((x) => x.id !== id);
      if (active === id) setActive(rest.at(-1)?.id ?? "");
      return rest;
    });
  };

  const shown = schema.filter((s) => s.name.toLowerCase().includes(filter.toLowerCase()));
  const mode = session.config.mode;

  return (
    <div className="app">
      <header>
        <Logo />
        <DbName session={session} as="strong" />
        <span className={`badge ${mode}`}>{mode === "open" ? "no auth" : mode === "entra" ? "Entra ID" : "token"}</span>
        {me && <span className={`badge level-${me.level}`}>{me.level}</span>}
        <span className="spacer" />
        {me && <span className="muted">{me.name}</span>}
        {mode !== "open" && <button onClick={() => session.logout()}>Sign out</button>}
      </header>
      <aside>
        <div className="aside-head">
          <input placeholder="Filter tables" value={filter} onChange={(e) => setFilter(e.target.value)} />
          <button title="Reload schema" onClick={loadSchema}>↻</button>
        </div>
        {schemaErr && <p className="err small">{schemaErr}</p>}
        {(["table", "view"] as const).map((kind) => {
          const items = shown.filter((s) => s.type === kind);
          if (!items.length) return null;
          return (
            <div key={kind}>
              <h4>{kind === "table" ? "Tables" : "Views"}</h4>
              <ul>
                {items.map((s) => (
                  <li key={s.name} className={active === `t:${s.name}` ? "on" : ""} onClick={() => open(s)} title={s.name}>
                    <span className="icon">{kind === "table" ? "▦" : "◫"}</span>{s.name}
                  </li>
                ))}
              </ul>
            </div>
          );
        })}
        {!schema.length && !schemaErr && <p className="muted small">No tables yet. Create one in a query tab.</p>}
      </aside>
      <main>
        {limits && limits.level !== "ok" && (
          <div className={`limits ${limits.level}`} role="status">
            {limits.messages?.map((m) => <p key={m}>{m}</p>)}
          </div>
        )}
        <nav className="tabs">
          {tabs.map((t, i) => (
            <span key={t.id} className={`tab ${t.id === active ? "on" : ""}`} onClick={() => setActive(t.id)}>
              {t.kind === "query" ? `Query ${tabs.slice(0, i + 1).filter((x) => x.kind === "query").length}` : t.name}
              <button className="x" onClick={(e) => { e.stopPropagation(); close(t.id); }}>×</button>
            </span>
          ))}
          <button className="tab add" onClick={newQuery} title="New query">+</button>
        </nav>
        {tabs.map((t) => (
          <div key={t.id} className="pane" hidden={t.id !== active}>
            {t.kind === "query" ? (
              <QueryPane session={session} onSchemaChange={loadSchema} />
            ) : (
              <TablePane session={session} name={t.name} view={t.view} sql={schema.find((s) => s.name === t.name)?.sql ?? ""} />
            )}
          </div>
        ))}
      </main>
    </div>
  );
}

function useHistory() {
  const [items, setItems] = useState<string[]>(() => JSON.parse(localStorage.getItem(HISTORY_KEY) ?? "[]"));
  const add = (sql: string) =>
    setItems((h) => {
      const next = [sql, ...h.filter((x) => x !== sql)].slice(0, 50);
      localStorage.setItem(HISTORY_KEY, JSON.stringify(next));
      return next;
    });
  return { items, add };
}

function QueryPane({ session, onSchemaChange }: { session: Session; onSchemaChange: () => void }) {
  const [sql, setSql] = useState("select name, type from sqlite_schema;");
  const [res, setRes] = useState<Result>();
  const [err, setErr] = useState<string>();
  const [ms, setMs] = useState<number>();
  const [busy, setBusy] = useState(false);
  const ref = useRef<HTMLTextAreaElement>(null);
  const history = useHistory();

  const run = async () => {
    const ta = ref.current!;
    const text = (ta.selectionStart !== ta.selectionEnd ? sql.slice(ta.selectionStart, ta.selectionEnd) : sql).trim();
    if (!text) return;
    setBusy(true);
    setErr(undefined);
    const t0 = performance.now();
    try {
      const r = await session.query(text);
      setRes(r);
      history.add(text);
      if (/^\s*(create|drop|alter)\b/i.test(text)) onSchemaChange();
    } catch (e) {
      setRes(undefined);
      setErr(e instanceof ApiError && e.status === 403 ? `${e.message} (your role is read-only)` : String((e as Error).message ?? e));
    } finally {
      setMs(Math.round(performance.now() - t0));
      setBusy(false);
    }
  };

  return (
    <div className="query">
      <div className="editor">
        <textarea
          ref={ref}
          spellCheck={false}
          value={sql}
          onChange={(e) => setSql(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); void run(); }
          }}
        />
        <div className="toolbar">
          <button className="primary" onClick={run} disabled={busy}>{busy ? "Running…" : "Run"}</button>
          <span className="muted small">Ctrl/⌘ + Enter · runs the selection if there is one · one statement at a time</span>
          <span className="spacer" />
          <select value="" onChange={(e) => e.target.value && setSql(e.target.value)} title="History">
            <option value="">History ({history.items.length})</option>
            {history.items.map((h, i) => <option key={i} value={h}>{h.slice(0, 80)}</option>)}
          </select>
        </div>
      </div>
      <ResultView res={res} err={err} ms={ms} />
    </div>
  );
}

function ResultView({ res, err, ms, footer }: { res?: Result; err?: string; ms?: number; footer?: React.ReactNode }) {
  const download = () => {
    const url = URL.createObjectURL(new Blob([toCSV(res!)], { type: "text/csv" }));
    Object.assign(document.createElement("a"), { href: url, download: "result.csv" }).click();
    URL.revokeObjectURL(url);
  };
  if (err) return <div className="result"><p className="err">{err}</p></div>;
  if (!res) return <div className="result muted small">Results appear here.</div>;
  return (
    <div className="result">
      <div className="meta small">
        {res.columns.length ? `${res.rows.length} row${res.rows.length === 1 ? "" : "s"}` : `${res.rows_affected} row(s) affected`}
        {res.truncated && " (truncated by the server)"}
        {ms !== undefined && ` · ${ms} ms`}
        {res.columns.length > 0 && <button className="link" onClick={download}>Download CSV</button>}
        {footer}
      </div>
      {res.columns.length > 0 && <Grid res={res} />}
    </div>
  );
}

function Grid({ res }: { res: Result }) {
  return (
    <div className="grid">
      <table>
        <thead><tr>{res.columns.map((c, i) => <th key={i}>{c}</th>)}</tr></thead>
        <tbody>
          {res.rows.map((row, i) => (
            <tr key={i}>{row.map((v, j) => <td key={j} className={v === null ? "null" : typeof v === "number" ? "num" : ""}>{cell(v)}</td>)}</tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function TablePane({ session, name, view, sql }: { session: Session; name: string; view: boolean; sql: string }) {
  const [sub, setSub] = useState<"data" | "structure">("data");
  const [page, setPage] = useState(0);
  const [count, setCount] = useState<number>();
  const [data, setData] = useState<Result>();
  const [err, setErr] = useState<string>();
  const [cols, setCols] = useState<Result>();
  const [idx, setIdx] = useState<Result>();
  const [ms, setMs] = useState<number>();

  const load = useCallback(async () => {
    setErr(undefined);
    const t0 = performance.now();
    try {
      setData(await session.query(`select * from ${ident(name)} limit ${PAGE} offset ${page * PAGE}`));
      setMs(Math.round(performance.now() - t0));
    } catch (e) {
      setErr(String((e as Error).message ?? e));
    }
  }, [session, name, page]);

  useEffect(() => { void load(); }, [load]);
  useEffect(() => {
    session.query(`select count(*) from ${ident(name)}`).then((r) => setCount(Number(r.rows[0][0])), () => {});
    session.query(`select cid, name, type, "notnull", dflt_value, pk, hidden from pragma_table_xinfo(?)`, [name]).then(setCols, () => {});
    session.query(`select name, "unique", origin, partial from pragma_index_list(?)`, [name]).then(setIdx, () => {});
  }, [session, name]);

  const pages = useMemo(() => (count === undefined ? undefined : Math.max(1, Math.ceil(count / PAGE))), [count]);

  return (
    <div className="table-pane">
      <div className="subtabs">
        <button className={sub === "data" ? "on" : ""} onClick={() => setSub("data")}>Data</button>
        <button className={sub === "structure" ? "on" : ""} onClick={() => setSub("structure")}>Structure</button>
        <span className="muted small">{view ? "view" : "table"} · {count ?? "…"} rows</span>
      </div>
      {sub === "data" ? (
        <ResultView
          res={data}
          err={err}
          ms={ms}
          footer={
            <span className="pager">
              <button disabled={page === 0} onClick={() => setPage((p) => p - 1)}>‹</button>
              page {page + 1}{pages ? ` of ${pages}` : ""}
              <button disabled={pages !== undefined && page + 1 >= pages} onClick={() => setPage((p) => p + 1)}>›</button>
              <button onClick={() => void load()} title="Reload">↻</button>
            </span>
          }
        />
      ) : (
        <div className="structure">
          <h4>Columns</h4>
          {cols ? <Grid res={cols} /> : <p className="muted small">…</p>}
          <h4>Indexes</h4>
          {idx?.rows.length ? <Grid res={idx} /> : <p className="muted small">None</p>}
          <h4>Definition</h4>
          <pre>{sql}</pre>
        </div>
      )}
    </div>
  );
}
