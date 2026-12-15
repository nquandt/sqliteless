#!/usr/bin/env bash
# Replica lifecycle for the harness. A "replica" is what Container Apps runs
# as one replica: for SQLite one container (or, with LAYOUT=sidecar, an init
# container, the main container, and a sidecar sharing its network and a
# replica-scoped volume).
#
#   <track>_up   NAME HOSTPORT   start a replica (blocks until it serves)
#   replica_stop NAME            SIGTERM main + sidecar together (graceful)
#   replica_kill NAME            SIGKILL (crash)
#   replica_rm   NAME            remove containers and volume
#
# Every run uses its own blob prefix (RUN), so runs never see each other.

HARNESS="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NET=sqlh
RUN=${RUN:-run$(date +%s)}
ACCOUNT=devstoreaccount1
KEY='Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=='
LEASE_TTL=${LEASE_TTL:-15s}
LEASE_RENEW=${LEASE_RENEW:-2s}
ARCHIVE_TIMEOUT=${ARCHIVE_TIMEOUT:-5}

now_ms() { date +%s%3N; }
log() { echo "[$(date +%T)] $*" >&2; }

azurite_up() {
  docker network inspect $NET >/dev/null 2>&1 || docker network create $NET >/dev/null
  if ! docker ps --format '{{.Names}}' | grep -x azurite >/dev/null; then
    docker rm -f azurite >/dev/null 2>&1
    # AZURITE_FIX (default 1) patches an Azurite bug that corrupts committed
    # blobs when an upload is aborted (tools/azurite-fix.js).
    local fix=""
    [ "${AZURITE_FIX:-1}" = 0 ] || fix="node /fix/azurite-fix.js && "
    docker run -d --name azurite --network $NET --network-alias $ACCOUNT.blob.azurite \
      -v "$HARNESS/certs:/certs:ro" -v "$HARNESS/tools/azurite-fix.js:/fix/azurite-fix.js:ro" \
      --entrypoint sh mcr.microsoft.com/azure-storage/azurite -c "${fix}exec azurite-blob --blobHost 0.0.0.0 \
      --skipApiVersionCheck --loose --disableTelemetry --cert /certs/azurite.crt --key /certs/azurite.key" >/dev/null
    wait_until 30 docker_logs_has azurite "successfully listens" ||
      { log "azurite did not start"; docker logs azurite 2>&1 | tail -5 >&2; exit 1; }
  fi
}

common_env() { # NAME
  echo "-e SSL_CERT_DIR=/etc/ssl/certs:/certs -v $HARNESS/certs:/certs:ro"
  echo "-e WARDEN_OWNER=$1 -e WARDEN_LEASE_TTL=$LEASE_TTL -e WARDEN_LEASE_RENEW=$LEASE_RENEW"
  echo "-e AZURE_STORAGE_ACCOUNT=$ACCOUNT -e AZURE_STORAGE_KEY=$KEY -e AZURE_BLOB_ENDPOINT=https://$ACCOUNT.blob.azurite:10000"
}

wait_until() { # timeout-seconds command...
  local deadline=$(( $(date +%s) + $1 )); shift
  until "$@" >/dev/null 2>&1; do
    [ "$(date +%s)" -ge "$deadline" ] && return 1
    sleep 0.1
  done
}

# A replica is a pod: one network namespace that outlives its containers, as in
# Container Apps. Without it the sidecar loses the network the moment the app
# container exits, and its final upload fails.
pod_up() { # NAME HOSTPORT CONTAINERPORT
  docker run -d --name "$1-pod" --network $NET -p "$2:$3" --entrypoint /busybox/sleep sqliteless-sqlite 2147483647 >/dev/null
}

# ---------- SQLite track (quicSQL + warden + Litestream) ----------

# Q_DB (default app) and Q_TOKEN (default none) pick the database and token.
sqlite_q() { # HOSTPORT SQL
  curl -sf -m "${Q_TIMEOUT:-5}" ${Q_TOKEN:+-H "Authorization: Bearer $Q_TOKEN"} \
    "http://127.0.0.1:$1/${Q_DB:-app}/query" -d "{\"sql\":\"$2\"}"
}

# LAYOUT=single (default): one container runs `warden serve` with Blob set,
# which restores, serves, replicates and hands over in one process.
# LAYOUT=sidecar: init container + main (`serve`) + sidecar (`sqlite-run`).
#
# EXTRA_ENV adds docker flags to the single container, e.g. "-e SQLITELESS_MAX_DB_SIZE=64Mi".
# Optional replica size, as docker flags, e.g. RES_MAIN="--cpus 0.25 --memory 512m".
# RES_MAIN applies to the single container (or to init + main); RES_SIDE to
# the sidecar.
sqlite_up() { # NAME HOSTPORT
  if [ "${LAYOUT:-single}" = sidecar ]; then sqlite_up_sidecar "$@"; return; fi
  local n=$1 port=$2 t0; t0=$(now_ms)
  docker volume create "vol-$n" >/dev/null
  pod_up "$n" "$port" 7775
  # shellcheck disable=SC2046
  docker run -d --name "$n" --network "container:$n-pod" ${RES_MAIN:-} -v "vol-$n:/data" $(common_env "$n") \
    -e WARDEN_PREFIX="db/$RUN/app" -e SQLITELESS_OPEN=true ${EXTRA_ENV:-} sqliteless-sqlite serve >/dev/null
  # Stop waiting as soon as the container exits: a replica that dies in init
  # must fail the run with its logs, not hang until an outer timeout.
  wait_until 600 init_done_or_exited "$n"
  docker_logs_has "$n" "init done" || { init_failed "$n"; return 1; }
  local t_init; t_init=$(now_ms)
  wait_until 60 sqlite_q "$port" "SELECT 1" || { log "$n never served"; replica_logs "$n"; return 1; }
  local t_ready; t_ready=$(now_ms)
  echo "{\"replica\":\"$n\",\"layout\":\"single\",\"init_ms\":$((t_init - t0)),\"ready_ms\":$((t_ready - t0))}"
}
# grep reads all its input: with -q it exits at the first match, docker logs
# then dies of SIGPIPE, and under pipefail the check fails though the line is there.
docker_logs_has() { docker logs "$1" 2>&1 | grep -F "$2" >/dev/null; }
# Exited or dead, not merely "not running yet": a just-started container can
# briefly read Running=false.
exited() { case "$(docker inspect -f '{{.State.Status}}' "$1" 2>/dev/null)" in exited|dead|"") return 0 ;; esac; return 1; }
init_done_or_exited() { docker_logs_has "$1" "init done" || exited "$1"; }
init_failed() { # NAME   (keeps the logs under $OUT and shows the tail)
  log "$1 init failed: $(docker inspect -f 'running={{.State.Running}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}} err={{.State.Error}}' "$1" 2>&1)"
  replica_logs "$1"
  tail -5 "$OUT/$RUN-$1-main.log" >&2
}

sqlite_up_sidecar() { # NAME HOSTPORT
  local n=$1 port=$2 t0; t0=$(now_ms)
  docker volume create "vol-$n" >/dev/null
  # shellcheck disable=SC2046
  docker run --rm --name "$n-init" --network $NET ${RES_MAIN:-} -v "vol-$n:/data" $(common_env "$n") \
    -e WARDEN_PREFIX="db/$RUN/app" sqliteless-sqlite sqlite-init 2> "$OUT/$RUN-$n-init.log" || {
      log "$n init failed"; tail -5 "$OUT/$RUN-$n-init.log" >&2; return 1; }
  local t_init; t_init=$(now_ms)
  pod_up "$n" "$port" 7775
  docker run -d --name "$n" --network "container:$n-pod" ${RES_MAIN:-} -v "vol-$n:/data" -e SQLITELESS_OPEN=true sqliteless-sqlite serve >/dev/null
  # shellcheck disable=SC2046
  docker run -d --name "$n-warden" --network "container:$n-pod" ${RES_SIDE:-} -v "vol-$n:/data" $(common_env "$n") \
    -e WARDEN_PREFIX="db/$RUN/app" sqliteless-sqlite sqlite-run >/dev/null
  wait_until 60 sqlite_q "$port" "SELECT 1" || { log "$n never served"; return 1; }
  local t_ready; t_ready=$(now_ms)
  echo "{\"replica\":\"$n\",\"layout\":\"sidecar\",\"init_ms\":$((t_init - t0)),\"ready_ms\":$((t_ready - t0))}"
}

# ---------- Postgres track (postgres + WAL-G + warden) ----------

pg_env() { # NAME
  common_env "$1"
  echo "-e WARDEN_PREFIX=pg/$RUN/app -e PGDATA=/var/lib/postgresql/pgdata"
  echo "-e WALG_AZ_PREFIX=azure://sqliteless/pg/$RUN/app/walg"
  echo "-e AZURE_STORAGE_ACCESS_KEY=$KEY -e AZURE_ENDPOINT_SUFFIX=azurite:10000"
  echo "-e WALG_COMPRESSION_METHOD=lz4 -e WALG_UPLOAD_CONCURRENCY=8 -e WALG_DOWNLOAD_CONCURRENCY=8"
}

pg_url() { echo "postgres://postgres:postgres@127.0.0.1:$1/postgres?sslmode=disable"; }
pg_q() { # HOSTPORT SQL
  psql -X -q -t -A "$(pg_url "$1")" -c "$2"
}
pg_writable() { [ "$(pg_q "$1" 'SELECT NOT pg_is_in_recovery()')" = "t" ]; }

pg_up() { # NAME HOSTPORT
  local n=$1 port=$2 t0; t0=$(now_ms)
  docker volume create "vol-$n" >/dev/null
  # shellcheck disable=SC2046
  docker run --rm --name "$n-init" --network $NET -v "vol-$n:/var/lib/postgresql" $(pg_env "$n") \
    sqliteless-pg warden pg-init 2> "$OUT/$RUN-$n-init.log" || {
      log "$n init failed"; tail -5 "$OUT/$RUN-$n-init.log" >&2; return 1; }
  local t_init; t_init=$(now_ms)
  pod_up "$n" "$port" 5432
  # shellcheck disable=SC2046
  docker run -d --name "$n" --network "container:$n-pod" -v "vol-$n:/var/lib/postgresql" $(pg_env "$n") \
    -e POSTGRES_PASSWORD=postgres --entrypoint warden sqliteless-pg \
    pg-wrap docker-entrypoint.sh postgres \
    -c wal_level=replica -c archive_mode=on -c "archive_command=wal-g wal-push %p" \
    -c archive_timeout="$ARCHIVE_TIMEOUT" -c listen_addresses='*' >/dev/null
  # shellcheck disable=SC2046
  docker run -d --name "$n-warden" --network "container:$n-pod" -v "vol-$n:/var/lib/postgresql" $(pg_env "$n") \
    sqliteless-pg warden pg-run >/dev/null
  wait_until 300 pg_writable "$port" || { log "$n never became writable"; return 1; }
  local t_ready; t_ready=$(now_ms)
  echo "{\"replica\":\"$n\",\"init_ms\":$((t_init - t0)),\"ready_ms\":$((t_ready - t0))}"
}

# ---------- both ----------

replica_stop() { # NAME   (SIGTERM to main and sidecar at the same time, like a pod)
  local p1 p2
  docker stop -t 60 "$1-warden" >/dev/null 2>&1 & p1=$!
  docker stop -t 60 "$1" >/dev/null 2>&1 & p2=$!
  wait "$p1" "$p2"
}
replica_kill() { docker kill -s KILL "$1-warden" "$1" >/dev/null 2>&1; }
replica_logs() { # NAME   (per run, so a later cleanup never overwrites them)
  docker inspect "$1" >/dev/null 2>&1 || return 0
  docker logs "$1" > "$OUT/$RUN-$1-main.log" 2>&1
  docker inspect "$1-warden" >/dev/null 2>&1 && docker logs "$1-warden" > "$OUT/$RUN-$1-warden.log" 2>&1
}
replica_rm() {
  replica_logs "$1" 2>/dev/null
  docker rm -f "$1-init" "$1-warden" "$1" "$1-pod" >/dev/null 2>&1
  docker volume rm "vol-$1" >/dev/null 2>&1 || true
}
