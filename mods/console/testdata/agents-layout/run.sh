#!/usr/bin/env bash
# Run from the repository root. Optional BASELINE uses an archived native tree.
set -euo pipefail
umask 077
here=$(cd "$(dirname "$0")" && pwd)
scratch=$(mktemp -d /tmp/agents-layout.XXXXXX)
cleanup() {
  if [[ -n ${server_pid:-} ]]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  if [[ -f "$scratch/db/postmaster.pid" ]]; then
    pg_ctl -D "$scratch/db" -m fast -w stop >/dev/null
  fi
  rm -rf "$scratch"
  echo 'Owned fixture server and private PostgreSQL stopped; scratch removed.'
}
trap cleanup EXIT
trap 'exit 130' INT TERM
initdb -D "$scratch/db" -U fixture --no-locale -A trust >/dev/null
pg_ctl -D "$scratch/db" -l "$scratch/postgres.log" -o "-k $scratch -c listen_addresses='' -p 5432" -w start >/dev/null
if [[ -n ${BASELINE:-} ]]; then
  mkdir "$scratch/source"
  git archive "$BASELINE" | tar -x -C "$scratch/source"
  (cd "$scratch/source"; go build -o "$scratch/fixture" "$here/main.go")
else
  go build -o "$scratch/fixture" "$here/main.go"
fi
fail=0
for viewport in desktop mobile; do
  for org in red blue; do createdb -h "$scratch" -p 5432 -U fixture "$org"; done
  "$scratch/fixture" "$scratch" > "$scratch/origins" & server_pid=$!
  for ((i=0; i<200; i++)); do
    [[ $(wc -l < "$scratch/origins") -lt 2 ]] || break
    kill -0 "$server_pid"
    sleep .1
  done
  [[ $(wc -l < "$scratch/origins") -eq 2 ]]
  VIEWPORT="$viewport" node "$here/browser.cjs" "$scratch/origins" "$scratch" || fail=1
  kill "$server_pid"
  wait "$server_pid" 2>/dev/null || true
  unset server_pid
  for org in red blue; do dropdb -h "$scratch" -p 5432 -U fixture "$org"; done
done
exit "$fail"
