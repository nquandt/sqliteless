# Postgres track: one image, three roles.
#   init container:  warden pg-init        (root)
#   main container:  postgres (docker-entrypoint.sh) with WAL archiving to WAL-G
#   main:            warden pg-wrap docker-entrypoint.sh postgres ...
#   sidecar:         warden pg-run
FROM postgres:17
COPY bin/wal-g /usr/local/bin/wal-g
COPY bin/warden /usr/local/bin/warden
