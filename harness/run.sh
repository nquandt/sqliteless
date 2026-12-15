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
#   ./run.sh sqlite import                warden import of a local file; refusals; --replace
#   ./run.sh sqlite multidb               two databases: tokens, one handed over alone, rollout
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

# import (issue #16): a local SQLite file in WAL mode, with a -wal (the server
# that wrote it was killed), imported into an empty prefix. An instance started
# there has every table and row, and the source file is unchanged. A second
# import is refused while the instance runs (lease) and after it stopped (not
# empty). --replace puts the file's state back and keeps the old history,
# which restores with the row written after the import.
scen_import() {
  [ "$TRACK" = sqlite ] || { echo "import: sqlite only" >&2; return 2; }
  export RUN="$TRACK-import-$(date +%s)"
  cleanup; replica_rm rc
  docker volume rm vol-import >/dev/null 2>&1; docker volume create vol-import >/dev/null
  local ilog="$OUT/$RUN-import.log"
  imp() { # ARGS...   (warden import, as docs/setup.md runs it)
    echo "== import $*" >> "$ilog"
    # shellcheck disable=SC2046
    docker run --rm --network $NET -v vol-import:/src $(common_env import) -e WARDEN_PREFIX="db/$RUN/app" \
      sqliteless-sqlite import "$@" 2>> "$ilog"; }
  sums() { docker run --rm -v vol-import:/src --entrypoint /busybox/sh sqliteless-sqlite -c \
    'cd /src && /busybox/ls source.db* && /busybox/sha256sum source.db*'; }
  served() { # NAME PORT FILE   (a plain server on a file in vol-import, no Blob)
    docker run -d --name "$1" -p "$2:7775" -v vol-import:/src -e WARDEN_DB="/src/$3" -e SQLITELESS_OPEN=true \
      sqliteless-sqlite serve >/dev/null
    wait_until 30 sqlite_q "$2" "SELECT 1" || { log "$1 never served"; docker logs "$1" 2>&1 | tail -5 >&2; return 1; }; }
  counts() { echo "$(count "$1" users)/$(count "$1" orders)/$(count "$1" notes)"; }

  # The source: three tables and an index, written by a plain server, then killed.
  # (quicSQL opens a file, it does not create one: an empty file is an empty database.)
  docker run --rm -v vol-import:/src --entrypoint /busybox/touch sqliteless-sqlite /src/source.db
  served rc $PB source.db || return 1
  local s
  for s in "CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT)" "CREATE INDEX users_name ON users(name)" \
    "CREATE TABLE orders(id INTEGER PRIMARY KEY, user_id INT, total REAL)" "CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT)" \
    "INSERT INTO users(name) VALUES ('ann'), ('bob'), ('cy')" \
    "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 250) INSERT INTO orders(user_id, total) SELECT x % 3 + 1, x * 1.5 FROM c" \
    "INSERT INTO notes(body) VALUES ('hello')"; do
    q $PB "$s" >/dev/null || { log "source: $s failed"; return 1; }
  done
  local want; want=$(counts $PB)
  docker kill -s KILL rc >/dev/null; docker rm rc >/dev/null
  local before; before=$(sums)
  local wal=false; echo "$before" | grep -qx 'source.db-wal' && wal=true

  imp /src/source.db || { log "import failed"; tail -5 "$ilog" >&2; return 1; }
  local untouched=false; [ "$(sums)" = "$before" ] && untouched=true
  local logged=false
  grep -q 'name=users rows=3' "$ilog" && grep -q 'name=orders rows=250' "$ilog" && grep -q 'name=notes rows=1' "$ilog" && logged=true

  local a; a=$(up ra $PA) || return 1
  local got; got=$(counts $PA)
  local held=false; imp /src/source.db || { tail -3 "$ilog" | grep -q "lease is held" && held=true; }
  q $PA "INSERT INTO notes(body) VALUES ('after')" >/dev/null
  replica_stop ra; replica_logs ra
  local notempty=false; imp /src/source.db || { tail -3 "$ilog" | grep -q "is not empty" && notempty=true; }

  imp --replace /src/source.db || { log "import --replace failed"; tail -5 "$ilog" >&2; return 1; }
  local moved; moved=$(grep -o 'prefix=[^ ]*-replaced-[^ ]*' "$ilog" | tail -1 | cut -d= -f2)
  local b; b=$(up rb $PB) || return 1
  local replaced; replaced=$(counts $PB)
  replica_logs rb; replica_rm rb
  # shellcheck disable=SC2046
  docker run --rm --network $NET -v vol-import:/src $(common_env restore) -e WARDEN_PREFIX="$moved" \
    sqliteless-sqlite restore -o /src/old.db 2>> "$ilog" || { log "restore of $moved failed"; return 1; }
  served rc $PB old.db || return 1
  local old; old=$(counts $PB)
  replica_rm rc

  local ok=false
  [ "$want" = 3/250/1 ] && [ "$got" = "$want" ] && [ $wal = true ] && [ $untouched = true ] && [ $logged = true ] &&
    [ $held = true ] && [ $notempty = true ] && [ "$replaced" = 3/250/1 ] && [ "$old" = 3/250/2 ] && ok=true
  record "{\"track\":\"$TRACK\",\"scenario\":\"import\",\"source\":\"$want\",\"source_wal\":$wal,\"instance\":\"$got\",\"source_untouched\":$untouched,\"counts_logged\":$logged,\"refused_while_running\":$held,\"refused_not_empty\":$notempty,\"after_replace\":\"$replaced\",\"old_history\":\"$old\",\"moved_to\":\"$moved\",\"ok\":$ok,\"a\":$a,\"b\":$b}"
  cleanup; docker volume rm vol-import >/dev/null 2>&1
  [ $ok = true ]
}

# multidb (issue #15): one deployment serves two databases, "one" and "two",
# each with its own token, prefix and lease. Tokens do not cross. Then B starts
# with "two" only: A hands over "two" alone and keeps serving "one" (no failed
# request on "one"). Then C starts with both: A and B hand over and exit by
# themselves. Every acknowledged write of each database is on C.
scen_multidb() {
  [ "$TRACK" = sqlite ] || { echo "multidb: sqlite only" >&2; return 2; }
  export RUN="$TRACK-multidb-$(date +%s)"
  local PC=37775
  cleanup; replica_rm rc
  local T1=tok-one-0123456789abcdef T2=tok-two-0123456789abcdef R2=read-two-0123456789abcdef
  local both="-e SQLITELESS_DATABASES=one,two -e SQLITELESS_TOKEN_ONE=$T1 -e SQLITELESS_TOKEN_TWO=$T2 -e SQLITELESS_READ_TOKEN_TWO=$R2"
  code() { # PORT PATH TOKEN SQL   (HTTP status of a /query)
    curl -s -o /dev/null -w '%{http_code}' -m 5 ${3:+-H "Authorization: Bearer $3"} "http://127.0.0.1:$1$2" -d "{\"sql\":\"$4\"}"; }
  writer() { # NAME PORT DB TOKEN
    echo "http://127.0.0.1:$2/$3/" > "$OUT/$RUN-$1.target"
    AUTH_TOKEN=$4 node driver/writer.mjs sqlite "$OUT/$RUN-$1.target" "$OUT/$RUN-$1" 20 > /dev/null 2>&1 & }

  local a; a=$(EXTRA_ENV="$both" Q_DB=one Q_TOKEN=$T1 up ra $PA) || return 1
  code $PA /one/query $T1 "CREATE TABLE t(id INTEGER PRIMARY KEY, at TEXT)" >/dev/null
  code $PA /two/query $T2 "CREATE TABLE t(id INTEGER PRIMARY KEY, at TEXT)" >/dev/null
  code $PA /one/query $T1 "CREATE TABLE only_one(x)" >/dev/null
  # Tokens and paths: "want got" pairs.
  local iso
  iso="200:$(code $PA /one/query $T1 'SELECT 1') 403:$(code $PA /two/query $T1 'SELECT 1') 403:$(code $PA /one/query $T2 'SELECT 1')"
  iso="$iso 200:$(code $PA /two/query $R2 'SELECT 1') 403:$(code $PA /two/query $R2 'INSERT INTO t(at) VALUES (1)') 403:$(code $PA /one/query $R2 'SELECT 1')"
  iso="$iso 401:$(code $PA /one/query '' 'SELECT 1') 404:$(code $PA /three/query $T1 'SELECT 1') 404:$(code $PA /query $T1 'SELECT 1')"
  local isolated=true p; for p in $iso; do [ "${p%%:*}" = "${p#*:}" ] || isolated=false; done
  # one's table is not in two (an SQL error comes back in the body).
  curl -s -m 5 -H "Authorization: Bearer $T2" "http://127.0.0.1:$PA/two/query" -d '{"sql":"SELECT * FROM only_one"}' |
    grep -q "no such table: only_one" || { isolated=false; iso="$iso only_one-in-two"; }

  writer w1 $PA one $T1; local W1=$!
  writer w2 $PA two $T2; local W2=$!
  sleep 5
  # B takes "two" only. Meanwhile probe "one" on A: it must keep answering.
  ( while :; do echo "$(code $PA /one/query $T1 "INSERT INTO only_one VALUES (1)")"; sleep 0.1; done ) > "$OUT/$RUN-probe" 2>/dev/null &
  local PROBE=$!
  local b; b=$(EXTRA_ENV="-e SQLITELESS_DATABASES=two -e SQLITELESS_TOKEN_TWO=$T2" Q_DB=two Q_TOKEN=$T2 up rb $PB) || { kill $W1 $W2 $PROBE; return 1; }
  echo "http://127.0.0.1:$PB/two/" > "$OUT/$RUN-w2.target"
  sleep 5
  kill $PROBE; wait $PROBE 2>/dev/null
  local probes probe_bad; probes=$(wc -l < "$OUT/$RUN-probe"); probe_bad=$(grep -cv '^200$' "$OUT/$RUN-probe")
  local a_up=false; exited ra || a_up=true
  local two_on_a; two_on_a=$(code $PA /two/query $T2 'SELECT 1')
  local alone=false; docker_logs_has ra "the other databases keep serving" && alone=true

  # C takes both: A and B hand over everything and exit by themselves.
  local c; c=$(EXTRA_ENV="$both" Q_DB=one Q_TOKEN=$T1 up rc $PC) || { kill $W1 $W2; return 1; }
  echo "http://127.0.0.1:$PC/one/" > "$OUT/$RUN-w1.target"
  echo "http://127.0.0.1:$PC/two/" > "$OUT/$RUN-w2.target"
  local exits=false; wait_until 90 sh -c "docker inspect -f '{{.State.Status}}' ra rb | grep -vx exited | grep -q . && exit 1 || exit 0" && exits=true
  local codes; codes=$(docker inspect -f '{{.Name}}={{.State.ExitCode}}' ra rb | tr '\n' ' ')
  sleep 3
  kill -TERM $W1 $W2; wait $W1 $W2 2>/dev/null
  local v1 v2
  v1=$(AUTH_TOKEN=$T1 node driver/verify.mjs sqlite "http://127.0.0.1:$PC/one/" "$OUT/$RUN-w1.acks")
  v2=$(AUTH_TOKEN=$T2 node driver/verify.mjs sqlite "http://127.0.0.1:$PC/two/" "$OUT/$RUN-w2.acks")
  # restore and import name the database with --db.
  local rl="$OUT/$RUN-restore.log" restore=false
  # shellcheck disable=SC2046
  docker run --rm --network $NET $(common_env restore) -e WARDEN_PREFIX="db/$RUN/app" -e SQLITELESS_DATABASES=one,two \
    sqliteless-sqlite restore --list > "$rl" 2>&1 && restore=wrong
  if [ $restore = false ] && grep -q -- "--db" "$rl"; then
    # shellcheck disable=SC2046
    docker run --rm --network $NET $(common_env restore) -e WARDEN_PREFIX="db/$RUN/app" -e SQLITELESS_DATABASES=one,two \
      sqliteless-sqlite restore --db two --list >> "$rl" 2>&1 &&
    # shellcheck disable=SC2046
    docker run --rm --network $NET $(common_env restore) -e WARDEN_PREFIX="db/$RUN/two" \
      sqliteless-sqlite restore --list >> "$rl" 2>&1 && restore=true
  fi
  # A copy of two (restore --db) imported into one: refused, one's lease is held.
  local held=false
  # shellcheck disable=SC2046
  docker run --rm --network $NET $(common_env import) -e WARDEN_PREFIX="db/$RUN/app" -e SQLITELESS_DATABASES=one,two \
    --entrypoint /busybox/sh sqliteless-sqlite -c 'cd /tmp && /usr/local/bin/warden restore --db two -o x.db && /usr/local/bin/warden import --db one x.db' >> "$rl" 2>&1 ||
    { tail -3 "$rl" | grep -q "lease is held" && held=true; }
  replica_logs ra; replica_logs rb; replica_logs rc

  local ok=false
  [ $isolated = true ] && [ "$probe_bad" = 0 ] && [ "$probes" -gt 10 ] && [ $a_up = true ] && [ "$two_on_a" = 503 ] &&
    [ $alone = true ] && [ $exits = true ] && echo "$v1" | grep -q '"lost":0,' && echo "$v2" | grep -q '"lost":0,' &&
    [ $restore = true ] && [ $held = true ] && ok=true
  record "{\"track\":\"$TRACK\",\"scenario\":\"multidb\",\"ok\":$ok,\"isolation\":\"$iso\",\"isolated\":$isolated,\"one_probes\":$probes,\"one_probe_failures\":$probe_bad,\"a_up_after_b\":$a_up,\"two_on_a\":$two_on_a,\"handed_over_alone\":$alone,\"a_b_exited\":$exits,\"exit_codes\":\"$codes\",\"restore_db\":\"$restore\",\"import_lease_held\":$held,\"a\":$a,\"b\":$b,\"c\":$c,\"w1\":$(cat "$OUT/$RUN-w1.json"),\"w2\":$(cat "$OUT/$RUN-w2.json"),\"verify1\":$v1,\"verify2\":$v2}"
  [ -n "${KEEP:-}" ] || { cleanup; replica_rm rc; }
  [ $ok = true ]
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
  import) scen_import ;;
  multidb) scen_multidb ;;
  all)
    scen_rollout; scen_crash; scen_chain
    for mb in 10 100 1000; do scen_coldstart $mb; done ;;
  *) echo "unknown scenario $SCEN" >&2; exit 2 ;;
esac
