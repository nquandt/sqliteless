# SQLite track: one image, three roles.
#   init container:  warden sqlite-init
#   main container:  quicsql --config /etc/quicsql/quicsql.yaml
#   sidecar:         warden sqlite-run
# Binaries are built on the host (see harness/build.sh) and copied in.
FROM gcr.io/distroless/static-debian12:debug
COPY bin/quicsql /usr/local/bin/quicsql
COPY bin/warden /usr/local/bin/warden
COPY images/sqlite/quicsql.yaml /etc/quicsql/quicsql.yaml
WORKDIR /data
ENTRYPOINT []
CMD ["quicsql", "--config", "/etc/quicsql/quicsql.yaml"]
