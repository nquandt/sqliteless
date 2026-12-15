#!/bin/sh
# Run a go command on the image's build: quicSQL built into warden.
#
#   ./build.sh build -o <output> [go build flags...] ./cmd/warden
#   ./build.sh test ./...      (the tests, on the same SQLite driver)
#
# quicSQL's SQLite driver, gosqlite.org, is a fork of modernc.org/sqlite (which
# Litestream uses), and both register the database/sql driver name "sqlite" at
# init: two registrations of one name panic. This build drops modernc's: it
# points modernc.org/sqlite at a copy of the pinned module (symlinks, plus one
# patched file) through a temporary go.mod, so gosqlite.org serves "sqlite"
# for quicSQL, Litestream and warden alike. Both run on the same
# modernc.org/sqlite/lib SQLite library. quicSQL itself is a patched copy too
# (patches/, see below). A plain `go build ./cmd/warden`
# leaves quicSQL out and runs a quicsql binary from PATH instead.
set -eu
cmd=${1:?usage: build.sh build|test|vet [go flags and packages...]}
shift
cd "$(dirname "$0")"
src=$(go list -m -f '{{.Dir}}' modernc.org/sqlite)/sqlite.go
line='	sql.Register(driverName, newDriver())'
if [ "$(grep -cxF "$line" "$src")" != 1 ]; then
  echo "build.sh: modernc.org/sqlite changed; update the patch for $src" >&2
  exit 1
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cp -rs "$(dirname "$src")" "$tmp/sqlite"
chmod -R u+w "$tmp/sqlite"
rm "$tmp/sqlite/sqlite.go"
awk -v l="$line" '$0 == l { print "\t_, _ = sql.Register, newDriver // \"sqlite\" is gosqlite.org (warden/build.sh)"; next } { print }' "$src" > "$tmp/sqlite/sqlite.go"
# quicSQL gets the patches in patches/quicsql-*.patch: a copy of the pinned
# module (a real copy, ~2 MB: go:embed refuses symlinks), patched. Each patch
# says why; drop it once the pinned quicSQL has the fix.
cp -r "$(go list -m -f '{{.Dir}}' quicsql.net)" "$tmp/quicsql"
chmod -R u+w "$tmp/quicsql"
for p in patches/quicsql-*.patch; do
  if ! (cd "$tmp/quicsql" && git apply -p1 "$OLDPWD/$p"); then
    echo "build.sh: $p does not apply to $(go list -m quicsql.net); update or drop it" >&2
    exit 1
  fi
done
cp go.mod "$tmp/go.mod"
cp go.sum "$tmp/go.sum"
go mod edit -modfile="$tmp/go.mod" -replace "modernc.org/sqlite=$tmp/sqlite" -replace "quicsql.net=$tmp/quicsql"
go "$cmd" -modfile="$tmp/go.mod" -tags quicsql "$@"
