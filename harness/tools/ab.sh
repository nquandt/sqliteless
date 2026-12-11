#!/usr/bin/env bash
# Usage (from repo root): build images sqliteless-sqlite:ship (image/Dockerfile) and
# sqliteless-sqlite:one (single binary), both on BASE=gcr.io/distroless/static-debian12:debug,
# and harness/bin/ltxcheck (cd warden && CGO_ENABLED=0 go build -o ../harness/bin/ltxcheck ./cmd/ltxcheck); then ROUNDS=20 harness/tools/ab.sh
# Alternate ship/one on the 1 GB cold start, clean storage per run; verify every LTX file.
S=${OUT_DIR:-/tmp/sqliteless-ab}; mkdir -p "$S"
cd /home/user/sqliteless/harness
source lib.sh
for i in $(seq ${ROUNDS:-10}); do
  for v in ship one; do
    docker rm -f azurite $(docker ps -aq) >/dev/null 2>&1; docker volume prune -af >/dev/null 2>&1
    docker tag sqliteless-sqlite:$v sqliteless-sqlite:latest
    out=$(timeout 300 ./run.sh sqlite coldstart 1000 2>&1); echo "$out" > $S/ab3-$v-$i.log
    peak=$(du -sh /var/lib/docker | cut -f1)
    run=$(ls -t results/logs | grep -o 'sqlite-cold1000-[0-9]*' | head -1)
    res=$(echo "$out" | grep -o '"rows_restored":[0-9]*' | tail -1)
    bad=$(docker run --rm --network $NET $(common_env x) -e BUCKET=sqliteless -v $PWD/bin/ltxcheck:/ltxcheck:ro --entrypoint /ltxcheck sqliteless-sqlite db/$run/app/ltx 2>&1 | grep -v 'verify=<nil>' | grep -v ': [0-9]* files, err=<nil>')
    echo "$v $i $run ${res:-FAILED} docker_after=$peak bad=[${bad}]"
  done
done
docker rm -f azurite $(docker ps -aq) >/dev/null 2>&1; docker volume prune -af >/dev/null 2>&1
