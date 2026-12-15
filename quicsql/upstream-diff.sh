#!/bin/sh
# The diff between this copy of quicSQL and the upstream release it is based
# on (the "Upstream:" line of SQLITELESS.md), fetched from the Go module proxy.
#
#   ./upstream-diff.sh           the unified diff (upstream -> here)
#   ./upstream-diff.sh --check   fail unless every changed file is listed in
#                                SQLITELESS.md and carries the notice
set -eu
cd "$(dirname "$0")"
ver=$(sed -n 's/^Upstream: quicsql\.net \(v[^ ]*\)$/\1/p' SQLITELESS.md)
[ -n "$ver" ] || { echo "upstream-diff.sh: no 'Upstream: quicsql.net vX' line in SQLITELESS.md" >&2; exit 1; }
up=$(GOFLAGS=-mod=mod go mod download -json "quicsql.net@$ver" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",*$/\1/p')
[ -d "$up" ] || { echo "upstream-diff.sh: could not fetch quicsql.net@$ver" >&2; exit 1; }
own='SQLITELESS.md upstream-diff.sh'
excl=''
for f in $own; do excl="$excl -x $f"; done

if [ "${1:-}" != --check ]; then
  # shellcheck disable=SC2086
  diff -ruN $excl "$up" . | sed "s#$up#a#; s#^+++ \./#+++ b/#" || true
  exit 0
fi

# shellcheck disable=SC2086
changed=$(diff -rqN $excl "$up" . | sed -n "s#^Files $up/\(.*\) and \./.* differ\$#\1#p") || true
fail=0
for f in $changed; do
  if ! grep -qF "\`$f\`" SQLITELESS.md; then
    echo "upstream-diff.sh: $f differs from quicsql.net@$ver but SQLITELESS.md does not list it" >&2
    fail=1
  fi
  case $f in
  *.go)
    if ! head -5 "$f" | grep -q 'Modified by sqliteless: see SQLITELESS.md'; then
      echo "upstream-diff.sh: $f lacks the '// Modified by sqliteless: see SQLITELESS.md (Dn).' notice" >&2
      fail=1
    fi
    ;;
  esac
done
[ $fail = 0 ] && echo "quicsql/ differs from quicsql.net@$ver in:" $changed
exit $fail
