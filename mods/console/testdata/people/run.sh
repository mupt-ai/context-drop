#!/usr/bin/env bash
# Run from the repository root. This owns a disposable PostgreSQL cluster.
set -euo pipefail
umask 077
: "${PLAYWRIGHT_MODULE:?Set to the absolute path of playwright/index.mjs}"
if [ -n "${PG_BINDIR:-}" ]; then export PATH="$PG_BINDIR:$PATH"; fi
proof=mods/console/testdata/people
base=$(mktemp -d /tmp/cdrop-people.XXXXXX)
server=""
cleanup() {
  if [ -n "$server" ]; then kill -TERM "$server" 2>/dev/null || true; wait "$server" || true; fi
  if [ -f "$base/data/postmaster.pid" ]; then pg_ctl -D "$base/data" stop -m fast >/dev/null; fi
  rm -rf "$base"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
initdb -D "$base/data" -U people_fixture --auth=trust --no-locale -E UTF8 >/dev/null
pg_ctl -D "$base/data" -l "$base/pg.log" -o "-k $base -h ''" start >/dev/null
export FIXTURE_DB="postgres://people_fixture@/postgres?host=$base&sslmode=disable"
go build -o "$base/fixture" "$proof/server.go"
"$base/fixture" "$FIXTURE_DB" > "$base/endpoints.json" &
server=$!
for i in {1..100}; do [ -s "$base/endpoints.json" ] && break; kill -0 "$server"; sleep .1; done
node "${1:-$proof/browser.mjs}" "$base/endpoints.json"
