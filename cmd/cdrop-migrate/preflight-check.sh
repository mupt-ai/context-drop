#!/usr/bin/env bash
# Run only inside rehearse.sh against its disposable cluster.
set -euo pipefail
cd "$(dirname "$0")"
[[ $1 == /tmp/cdrop-rehearse.* && -S $1/.s.PGSQL.5432 ]]
psql_local=(env -i PATH="$PATH" psql -XqAtw -v ON_ERROR_STOP=1 -h "$1" -p 5432 -U postgres -d postgres)
scopes=$("${psql_local[@]}" -f scope-inventory-fixture.sql)
[[ $scopes == $'0|0|0|0|0|0|0|0\n10|2|2|6|12|3|3|6' ]] || exit 1
python3 measure.py >"$1/measure.sql"
results=$("${psql_local[@]}" -v snapshot="$1/original.json" -v org=fixture -v measure="$1/measure.sql" <<'SQL'
SET search_path = pg_temp, pg_catalog;
\i ../../e2e/migration/testdata/legacy.sql
CREATE TEMP TABLE orgs AS SELECT 'fixture'::text AS id;
\o :snapshot
\i export.sql
\o
\i :measure
ALTER TABLE messages ADD COLUMN receipt text DEFAULT '', ADD COLUMN answer_at bigint DEFAULT 0;
UPDATE messages SET kind='ask',receipt='sending' WHERE id LIKE '1%';
CREATE TEMP TABLE relay AS SELECT false AS done;
CREATE TEMP TABLE pending_starts AS SELECT 1;
CREATE TEMP TABLE message_receipts AS SELECT '' AS state;
TRUNCATE extension_state;
INSERT INTO extension_state VALUES ('fixture','agents','{"agents":{"ops":{"pending":[{},{}],"turn":"active","unsettled":"active"}}}');
\i drain.sql
SQL
)
bytes=$(wc -c <"$1/original.json")
[[ $results == "1|$((bytes))|$((8388608-bytes))|f"$'\n1|0|1|0|2|1|1|1|1|1|1|1' ]] || { echo 'Offline size or drain check failed' >&2; exit 1; }
