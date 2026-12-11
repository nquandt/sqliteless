#!/usr/bin/env bash
# A/B two builds of the product image, tagged sqliteless-sqlite:ship and sqliteless-sqlite:one.
# For the single-binary decision (docs/notes/image-size.md), :ship was image/Dockerfile at
# 7b988e7 (warden + quicsql) and :one the single binary image/Dockerfile builds now.
# Usage (from repo root): build both on BASE=gcr.io/distroless/static-debian12:debug,
# and harness/bin/ltxcheck (cd warden && CGO_ENABLED=0 go build -o ../harness/bin/ltxcheck ./cmd/ltxcheck); then ROUNDS=20 harness/tools/ab.sh
# Alternate ship/one on the 1 GB cold start, clean storage per run; verify every LTX file.
# OUT_DIR (default /tmp/sqliteless-ab) gets each run's output and full ltxcheck listing.
# CAPTURE=1: for a corrupt file, save it from Blob and replica A's local copy (cap-<image>-<round>/).
# KEEP_AZ=1: keep Azurite's access log for each run (aborted uploads have no status).
S=${OUT_DIR:-/tmp/sqliteless-ab}; mkdir -p "$S"
cd /home/user/sqliteless/harness
source lib.sh
for i in $(seq ${ROUNDS:-10}); do
  for v in ship one; do
    docker rm -f azurite $(docker ps -aq) >/dev/null 2>&1; docker volume prune -af >/dev/null 2>&1
    docker tag sqliteless-sqlite:$v sqliteless-sqlite:latest
    out=$(timeout 300 ./run.sh sqlite coldstart 1000 2>&1); echo "$out" > $S/ab3-$v-$i.log
    peak=$(du -sh /var/lib/docker | cut -f1)
    # A run the outer timeout killed leaves its containers: keep their logs
    # before the next round removes them.
    [ -n "$(echo "$out" | grep -o '"rows_restored"')" ] || for c in $(docker ps -a --format '{{.Names}}'); do
      docker logs "$c" > "$S/ab3-$v-$i-$c.log" 2>&1
      docker inspect -f "$c exit={{.State.ExitCode}} oom={{.State.OOMKilled}} running={{.State.Running}}" "$c" >> "$S/ab3-$v-$i.log"
    done
    # KEEP_AZ=1: keep Azurite's access log for every run (aborted uploads show as status "-").
    [ -z "${KEEP_AZ:-}" ] || docker logs azurite > "$S/az-$v-$i.log" 2>&1
    run=$(ls -t results/logs | grep -o 'sqlite-cold1000-[0-9]*' | head -1)
    res=$(echo "$out" | grep -o '"rows_restored":[0-9]*' | tail -1)
    bad=$(docker run --rm --network $NET $(common_env x) -e BUCKET=sqliteless -v $PWD/bin/ltxcheck:/ltxcheck:ro --entrypoint /ltxcheck sqliteless-sqlite db/$run/app/ltx 2>&1 | tee $S/ab3-$v-$i.ltx | grep -v 'verify=<nil>' | grep -v ': [0-9]* files, err=<nil>')
    if [ -n "$bad" ] && [ -n "${CAPTURE:-}" ]; then
      # Keep both copies of each corrupt file: the blob (ltxcheck DUMP) and A's
      # local L0 file, which a failed run leaves on vol-ra.
      cap=$S/cap-$v-$i; mkdir -p $cap/blob $cap/local
      docker run --rm --network $NET $(common_env x) -e BUCKET=sqliteless -e DUMP=/dump -v $cap/blob:/dump \
        -v $PWD/bin/ltxcheck:/ltxcheck:ro --entrypoint /ltxcheck sqliteless-sqlite db/$run/app/ltx > $cap/ltxcheck.out 2>&1
      docker run --rm -v vol-ra:/v:ro -v $cap/local:/out --entrypoint /busybox/sh sqliteless-sqlite \
        -c 'cp /v/.app.db-litestream/ltx/0/* /out/ 2>&1; ls -la /v/.app.db-litestream/ltx/0' > $cap/local.ls 2>&1
    fi
    echo "$v $i $run ${res:-FAILED} docker_after=$peak bad=[${bad}]"
  done
done
docker rm -f azurite $(docker ps -aq) >/dev/null 2>&1; docker volume prune -af >/dev/null 2>&1
