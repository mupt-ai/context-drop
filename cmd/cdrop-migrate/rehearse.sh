#!/usr/bin/env bash
# No existing database, provider, or deployment credentials are needed.
set -euo pipefail
umask 077
if (( $# % 2 )); then
  echo 'usage: bash cmd/cdrop-migrate/rehearse.sh [ORG REVIEWED_MANIFEST] ...' >&2
  exit 2
fi
for cmd in initdb pg_ctl createdb jq; do
  command -v "$cmd" >/dev/null || { echo "Missing $cmd (requires PostgreSQL server tools and jq)" >&2; exit 1; }
done
root=$(cd "$(dirname "$0")/../.." && pwd)
if (( $# == 0 )) && [[ ! -f $root/go.mod ]]; then
  echo 'Supply ORG REVIEWED_MANIFEST pairs. Synthetic tests require a source checkout.' >&2
  exit 2
fi
work=$(mktemp -d /tmp/cdrop-rehearse.XXXXXXXX)
clean_env=(env -i PATH="$PATH" HOME="$work" PGUSER=postgres LC_ALL=C)
cleanup() {
  if [[ -f $work/db/postmaster.pid ]]; then
    "${clean_env[@]}" pg_ctl -D "$work/db" -m fast -w stop >/dev/null || {
      echo "Could not stop temporary PostgreSQL; inspect $work privately" >&2
      return 1
    }
  fi
  rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 1' INT TERM
"${clean_env[@]}" initdb -D "$work/db" -U postgres -E UTF8 --no-locale --auth-local=trust --auth-host=reject >/dev/null
"${clean_env[@]}" pg_ctl -D "$work/db" -l "$work/postgres.log" -o "-c listen_addresses='' -k $work -p 5432" -w start >/dev/null

if (( $# == 0 )); then
  # Socket-only tests skip on the TCP service used by normal CI.
  cd "$root"
  bash cmd/cdrop-migrate/inventory-all-check.sh "$work"
  bash cmd/cdrop-migrate/preflight-check.sh "$work"
  bash cmd/cdrop-migrate/history-check.sh "$work"
  python3 -I cmd/cdrop-migrate/review-memory-test.py
  "${clean_env[@]}" GOPATH="$(go env GOPATH)" GOCACHE="$(go env GOCACHE)" \
    CONTEXT_DROP_TEST_POSTGRES="postgres://postgres@/postgres?host=$work&port=5432" \
    go test -p 1 -race -count=1 -v ./e2e/migration ./e2e/server \
      -run '^(TestOfflineImport|TestOwnerSession)$/^ImportedHire$' | tee "$work/results"
  grep -q -- '--- PASS: TestOfflineImport ' "$work/results"
  grep -q -- '--- PASS: TestOwnerSession/ImportedHire ' "$work/results"
  set -- fixture "$root/e2e/server/testdata/import.json"
fi

if [[ -x $root/bin/cdrop-migrate && ! -f $root/go.mod ]]; then
  if [[ ${CDROP_SMOKE_PACKAGE:-} == 1 ]]; then
    (cd "$root" && "${clean_env[@]}" python3 -I deploy/native/smoke.py "$work")
  fi
  importer="$root/bin/cdrop-migrate"
else
  importer="$work/cdrop-migrate"
  (cd "$root" && go build -o "$importer" ./cmd/cdrop-migrate)
fi
index=0
while (( $# )); do
  index=$((index+1))
  db="rehearsal_$index"
  echo "Organization $index: testing a fresh offline database"
  [[ -f $2 ]] || { echo 'Missing reviewed manifest' >&2; exit 1; }
  # Freeze one bounded copy for all three passes, even if the source changes.
  head -c 8388609 <"$2" >"$work/input.json"
  "${clean_env[@]}" createdb -h "$work" -p 5432 "$db"
  run=("${clean_env[@]}" "$importer" --org "$1" --manifest "$work/input.json" --socket "$work" --database "$db")
  "${run[@]}" >"$work/plan"
  "${run[@]}" --apply >"$work/applied"
  "${run[@]}" >"$work/verify"
  jq -es '
    .[0] as $plan | .[1] as $applied | .[2] as $verify |
    if ($plan.applied == false and $plan.unchanged == 0 and $plan.inserts > 0 and
        ($plan | .applied = true) == $applied and $verify.applied == false and
        $verify.inserts == 0 and $verify.unchanged == $plan.inserts and
        ($plan.domains | map_values(.inserts)) == ($verify.domains | map_values(.unchanged)))
    then {verified: ($verify.domains | map_values(.unchanged)), excluded: $verify.excluded}
    else error("import counts did not reconcile") end' "$work/plan" "$work/applied" "$work/verify"
  shift 2
done
echo 'Rehearsal only. Review exclusions and compare against the source before cutover.'
