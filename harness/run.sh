#!/usr/bin/env bash
# Scenario runner. Results go to harness/results/<track>.jsonl.
#
#   ./run.sh <sqlite|pg> coldstart <MB>   seed MB, stop A, time B's cold start
#   ./run.sh <sqlite|pg> rollout          writes under load while B takes over from A
#   ./run.sh <sqlite|pg> crash            SIGKILL A under load, B takes over
#   ./run.sh <sqlite|pg> chain            A -> B (writes more) -> C; C must have everything
#   ./run.sh sqlite pitr                  write A, note time/TXID, write B; restore copies have A only
#   ./run.sh <sqlite|pg> all              rollout, crash, coldstart 10/100/1000
#   ./run.sh sqlite failfast              writes under load, then a stop: refused fast with 503
#   ./run.sh sqlite keepalive             as failfast, plus one keep-alive client: 503, not resets
#   ./run.sh sqlite errors                SQLite errors reach the client through execute and batch
set -uo pipefail
cd "$(dirname "$0")"
TRACK=$1; SCEN=$2; ARG=${3:-}
export OUT=${OUT:-$PWD/results/logs}
mkdir -p "$OUT" results
# shellcheck source=lib.sh
source ./lib.sh
azurite_up

if [ "$TRACK" = sqlite ]; then
  PA=17775; PB=27775
  up() { sqlite_up "$@"; }
  q() { sqlite_q "$@"; }
  url() { echo "http://127.0.0.1:$1/app/"; }
  schema() { q "$1" "CREATE TABLE IF NOT EXISTS t(id INTEGER PRIMARY KEY, at TEXT)" >/dev/null &&
             q "$1" "CREATE TABLE IF NOT EXISTS pad(id INTEGER PRIMARY KEY, b BLOB)" >/dev/null; }
  # Seeding gets its own timeout (SEED_TIMEOUT, default 60 s). A 24 MB chunk can
  # wait several seconds behind Litestream's forced TRUNCATE checkpoint, which it
  # runs when the WAL passes ~500 MB (see docs/notes/image-size.md); Q_TIMEOUT
  # (5 s) is for the writer probes that measure loss, not for bulk loading.
  seed_chunk() { # PORT FROM TO   (4000 random bytes a row: does not compress)
    Q_TIMEOUT=${SEED_TIMEOUT:-60} q "$1" "WITH RECURSIVE c(x) AS (SELECT $2 UNION ALL SELECT x+1 FROM c WHERE x < $3) INSERT INTO pad SELECT x, randomblob(4000) FROM c" >/dev/null; rc=$?; [ $rc = 0 ] || echo "curl rc=$rc after ${SECONDS}s" >&2; return $rc; }
  count() { q "$1" "SELECT count(*) FROM $2" | sed -E 's/.*"rows":\[\[([0-9]+)\]\].*/\1/'; }
  settle() { sleep 3; }
else
  PA=15432; PB=25432
  up() { pg_up "$@"; }
  q() { pg_q "$@"; }
  url() { pg_url "$1"; }
  schema() { q "$1" "CREATE TABLE IF NOT EXISTS t(id bigint PRIMARY KEY, at text); CREATE TABLE IF NOT EXISTS pad(id bigint PRIMARY KEY, b bytea)" >/dev/null; }
  seed_chunk() {
    q "$1" "INSERT INTO pad SELECT g, decode(string_agg(md5(random()::text || g::text || i::text), ''), 'hex')
            FROM generate_series($2, $3) g, generate_series(1, 250) i GROUP BY g" >/dev/null; }
  count() { q "$1" "SELECT count(*) FROM $2"; }
  # A fresh base backup so the restore is backup + a short WAL replay.
  settle() { docker exec -e PGHOST=127.0.0.1 -e PGUSER=postgres -e PGPASSWORD=postgres ra \
               wal-g backup-push /var/lib/postgresql/pgdata >/dev/null 2>&1; }
fi

record() { local r=$1; [ "$TRACK" = pg ] && r="${r%\}},\"archive_timeout_s\":$ARCHIVE_TIMEOUT}"; echo "$r" | tee -a "results/$TRACK.jsonl"; }
cleanup() { replica_rm ra; replica_rm rb; }

start_writer() { # PORT
  url "$1" > "$OUT/target"
  node driver/writer.mjs "$TRACK" "$OUT/target" "$OUT/$RUN-writer" 20 > /dev/null 2>&1 &
  WRITER=$!
}
stop_writer() { kill -TERM "$WRITER"; wait "$WRITER" 2>/dev/null; }

scen_rollout() {
  export RUN="$TRACK-rollout-$(date +%s)"
  cleanup
  up ra $PA >/dev/null || return 1
  schema $PA
  start_writer $PA
  sleep 5
  local t0 b; t0=$(now_ms)
  b=$(up rb $PB) || { stop_writer; return 1; }
  local t_b; t_b=$(now_ms)
  url $PB > "$OUT/target"              # ingress moves traffic to the healthy new replica
  replica_stop ra                      # ...then the old replica gets SIGTERM
  local t_stop; t_stop=$(now_ms)
  sleep 5
  local w v; stop_writer; w=$(cat "$OUT/$RUN-writer.json")
  v=$(node driver/verify.mjs "$TRACK" "$(url $PB)" "$OUT/$RUN-writer.acks")
  replica_logs ra; replica_logs rb
  record "{\"track\":\"$TRACK\",\"scenario\":\"rollout\",\"b\":$b,\"takeover_ms\":$((t_b - t0)),\"a_stop_ms\":$((t_stop - t_b)),\"writer\":$w,\"verify\":$v}"
  [ -n "${KEEP:-}" ] || cleanup
}

scen_crash() {
  export RUN="$TRACK-crash-$(date +%s)"
  cleanup
  up ra $PA >/dev/null || return 1
  schema $PA
  start_writer $PA
  sleep 5
  replica_kill ra
  local t0 b; t0=$(now_ms)
  b=$(up rb $PB) || { stop_writer; return 1; }
  local t_b; t_b=$(now_ms)
  url $PB > "$OUT/target"
  sleep 5
  local w v; stop_writer; w=$(cat "$OUT/$RUN-writer.json")
  v=$(node driver/verify.mjs "$TRACK" "$(url $PB)" "$OUT/$RUN-writer.acks")
  replica_logs rb
  record "{\"track\":\"$TRACK\",\"scenario\":\"crash\",\"b\":$b,\"recovery_ms\":$((t_b - t0)),\"writer\":$w,\"verify\":$v}"
  cleanup
}

scen_coldstart() { # MB
  local mb=$1 rows=$(( $1 * 1024 * 1024 / 4000 )) chunk=6000 i=1
  export RUN="$TRACK-cold$mb-$(date +%s)"
  cleanup
  up ra $PA >/dev/null || return 1
  schema $PA
  local t_seed; t_seed=$(now_ms)
  while [ $i -le $rows ]; do
    local to=$(( i + chunk - 1 )); [ $to -gt $rows ] && to=$rows
    seed_chunk $PA $i $to || { log "seed failed at $i"; replica_logs ra; return 1; }
    i=$(( to + 1 ))
  done
  local seed_ms=$(( $(now_ms) - t_seed ))
  settle
  replica_stop ra                      # graceful: final sync, handoff, release
  local b; b=$(up rb $PB) || return 1
  local n; n=$(count $PB pad)
  local vol; vol=$(docker run --rm -v vol-rb:/v --entrypoint /busybox/du sqliteless-sqlite -sm /v 2>/dev/null | cut -f1)
  replica_logs ra; replica_logs rb
  record "{\"track\":\"$TRACK\",\"scenario\":\"coldstart\",\"mb\":$mb,\"rows\":$rows,\"rows_restored\":${n:-0},\"seed_ms\":$seed_ms,\"disk_mb\":${vol:-0},\"b\":$b}"
  cleanup
}

scen_chain() { # three generations: A seeds, B (restored) writes more, C must have all of it
  export RUN="$TRACK-chain-$(date +%s)"
  cleanup; replica_rm rc
  up ra $PA >/dev/null || return 1
  schema $PA; seed_chunk $PA 1 3000
  replica_stop ra
  up rb $PB >/dev/null || return 1
  seed_chunk $PB 3001 6000
  q $PB "INSERT INTO t VALUES (1, 'b')" >/dev/null
  replica_stop rb
  replica_logs ra; replica_logs rb; replica_rm ra
  local c; c=$(up rc $PA) || return 1
  local n; n=$(count $PA pad); local nt; nt=$(count $PA t)
  replica_logs rc
  record "{\"track\":\"$TRACK\",\"scenario\":\"chain\",\"pad_rows\":${n:-0},\"pad_want\":6000,\"t_rows\":${nt:-0},\"c\":$c}"
  cleanup; replica_rm rc
}

scen_pitr() { # point-in-time restore: copies have A and not B; the live database keeps both
  [ "$TRACK" = sqlite ] || { echo "pitr: sqlite only" >&2; return 2; }
  export RUN="$TRACK-pitr-$(date +%s)"
  cleanup; replica_rm rc
  docker volume rm vol-pitr >/dev/null 2>&1; docker volume create vol-pitr >/dev/null
  vals() { q "$1" "SELECT group_concat(at) FROM (SELECT at FROM t ORDER BY id)" | sed -E 's/.*"rows":\[\["?([^]"]*)"?\]\].*/\1/'; }
  health() { docker exec ra /busybox/wget -qO- http://127.0.0.1:7790/health; }
  rtx() { health | sed -E 's/.*"replica_txid":"([0-9a-f]+)".*/\1/'; }
  # Blob has a TXID past $1 (fixed-width hex, so string order is numeric order).
  # A Litestream TXID covers every commit of one upload, not one SQLite transaction.
  past() { local r; r=$(rtx); [ ${#r} = 16 ] && [[ "$r" > "$1" ]]; }
  restore() { # ARGS...   (warden restore against the live prefix, as an operator would run it)
    # shellcheck disable=SC2046
    docker run --rm --network $NET -v vol-pitr:/out $(common_env restore) -e WARDEN_PREFIX="db/$RUN/app" \
      sqliteless-sqlite restore "$@" 2>> "$OUT/$RUN-restore.log"; }
  up ra $PA >/dev/null || return 1
  schema $PA
  sleep 2; local base; base=$(rtx)
  q $PA "INSERT INTO t VALUES (1, 'A')" >/dev/null
  wait_until 10 past "$base" || { log "A never synced"; return 1; }
  local txid ts; txid=$(rtx)
  sleep 1; ts=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ); sleep 1
  q $PA "INSERT INTO t VALUES (2, 'B')" >/dev/null
  wait_until 10 past "$txid" || { log "B never synced"; return 1; }
  local txid_b; txid_b=$(rtx)
  restore --list > "$OUT/$RUN-list.txt" || { log "restore --list failed"; return 1; }
  # By time, replicated to a new prefix, and an instance started from it.
  restore -o /out/by-time.db --timestamp "$ts" --to-prefix "db/$RUN/copy" || { log "restore by time failed"; tail -5 "$OUT/$RUN-restore.log" >&2; return 1; }
  local refused=false
  restore -o /out/by-time.db --timestamp "$ts" || { tail -2 "$OUT/$RUN-restore.log" | grep -F "already exists" >/dev/null && refused=true; }
  local b; b=$(EXTRA_ENV="-e WARDEN_PREFIX=db/$RUN/copy" up rb $PB) || return 1
  local copy_time; copy_time=$(vals $PB)
  replica_logs rb; replica_rm rb
  # By TXID, to a local file, served as a plain file (no Blob settings).
  restore -o /out/by-txid.db --txid "$txid" || { log "restore by txid failed"; tail -5 "$OUT/$RUN-restore.log" >&2; return 1; }
  docker run -d --name rc -p $PB:7775 -v vol-pitr:/data -e WARDEN_DB=/data/by-txid.db -e SQLITELESS_OPEN=true sqliteless-sqlite serve >/dev/null
  wait_until 30 sqlite_q $PB "SELECT 1" || { log "rc never served"; replica_logs rc; return 1; }
  local copy_txid; copy_txid=$(vals $PB)
  replica_rm rc
  # The live replica is untouched: still the writer, still has both, still writes.
  local writer=false; health | grep -F '"writer":true' >/dev/null && writer=true
  q $PA "INSERT INTO t VALUES (3, 'C')" >/dev/null
  local live; live=$(vals $PA)
  replica_logs ra
  local listed=false; grep -F "latest    txid $txid_b" "$OUT/$RUN-list.txt" >/dev/null && listed=true   # B was in Blob
  local ok=false
  [ $listed = true ] && [ "$copy_time" = A ] && [ "$copy_txid" = A ] && [ "$live" = "A,B,C" ] && [ $writer = true ] && [ $refused = true ] && ok=true
  record "{\"track\":\"$TRACK\",\"scenario\":\"pitr\",\"txid\":\"$txid\",\"txid_b\":\"$txid_b\",\"timestamp\":\"$ts\",\"copy_by_time\":\"$copy_time\",\"copy_by_txid\":\"$copy_txid\",\"live\":\"$live\",\"live_writer\":$writer,\"b_in_blob\":$listed,\"overwrite_refused\":$refused,\"ok\":$ok,\"b\":$b}"
  cleanup; docker volume rm vol-pitr >/dev/null 2>&1
  [ $ok = true ]
}

# failfast (issue #8): writes under load and an open transaction, then a stop.
# Each write sent after the stop must get 503 within 1 s, the transaction must
# commit, and B (restored) must have every acknowledged write and the
# transaction's rows. Single-container layout.
scen_failfast() {
  export RUN="$TRACK-failfast-$(date +%s)"
  cleanup
  up ra $PA >/dev/null || return 1
  schema $PA
  local f; f=$(node driver/failfast.mjs "$(url $PA)" "$OUT/$RUN-writer" ra)
  local b; b=$(up rb $PB) || return 1
  local v; v=$(node driver/verify.mjs "$TRACK" "$(url $PB)" "$OUT/$RUN-writer.acks")
  local ntx; ntx=$(count $PB "t WHERE id IN (-1, -2)")
  replica_logs ra; replica_logs rb
  local pass=false
  echo "$f" | grep -q '"pass":true' && echo "$v" | grep -q '"lost":0,' && [ "$ntx" = 2 ] && pass=true
  record "{\"track\":\"$TRACK\",\"scenario\":\"failfast\",\"pass\":$pass,\"b\":$b,\"tx_rows\":${ntx:-0},\"writer\":$f,\"verify\":$v}"
  [ -n "${KEEP:-}" ] || cleanup
  $pass
}

# keepalive (issue #14): as failfast with no transaction, plus one client on one
# keep-alive connection writing in a loop with no retry. Each request sent
# after the fence closes gets 503, not a reset, until the process exits.
scen_keepalive() {
  export RUN="$TRACK-keepalive-$(date +%s)"
  cleanup
  up ra $PA >/dev/null || return 1
  schema $PA
  local f; f=$(node driver/failfast.mjs "$(url $PA)" "$OUT/$RUN-writer" ra keepalive)
  local b; b=$(up rb $PB) || return 1
  local v; v=$(node driver/verify.mjs "$TRACK" "$(url $PB)" "$OUT/$RUN-writer.acks")
  replica_logs ra; replica_logs rb
  local pass=false
  echo "$f" | grep -q '"pass":true' && echo "$v" | grep -q '"lost":0,' && pass=true
  record "{\"track\":\"$TRACK\",\"scenario\":\"keepalive\",\"pass\":$pass,\"b\":$b,\"writer\":$f,\"verify\":$v}"
  [ -n "${KEEP:-}" ] || cleanup
  $pass
}

# errors (issue #11): the SQLite message and code reach @libsql/client through
# execute and batch (executeMultiple hides them; see docs/setup.md).
scen_errors() {
  export RUN="$TRACK-errors-$(date +%s)"
  cleanup
  up ra $PA >/dev/null || return 1
  local e; e=$(node driver/errors.mjs "$(url $PA)")
  replica_logs ra
  record "{\"track\":\"$TRACK\",\"scenario\":\"errors\",\"result\":${e:-null}}"
  cleanup
  echo "$e" | grep -q '^{"pass":true'
}

case "$SCEN" in
  rollout) scen_rollout ;;
  crash) scen_crash ;;
  coldstart) scen_coldstart "$ARG" ;;
  chain) scen_chain ;;
  pitr) scen_pitr ;;
  failfast) scen_failfast ;;
  keepalive) scen_keepalive ;;
  errors) scen_errors ;;
  all)
    scen_rollout; scen_crash; scen_chain
    for mb in 10 100 1000; do scen_coldstart $mb; done ;;
  *) echo "unknown scenario $SCEN" >&2; exit 2 ;;
esac
