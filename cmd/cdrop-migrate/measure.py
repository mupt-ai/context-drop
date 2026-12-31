"""Print SQL only. Never connect to a database or read a manifest.

Generate with python3 cmd/cdrop-migrate/measure.py. For an approved isolated
legacy restore only, use a read-only role and psql -X -v ON_ERROR_STOP=1.
Match the export's snapshot, session settings and UTF-8 client encoding.
Keep diagnostics private; a failed query is not a zero-byte result.

org_number matches inventory-all.sql on the same snapshot. This measures
Unix psql -XAt output before review, not import readiness. Recount the final
reviewed file with wc -c (owners, memory and formatting can change size).
"""

from pathlib import Path


export = Path(__file__).with_name('export.sql').read_text(encoding='utf-8').rstrip()
# Embed the one statement as a correlated scalar expression. Never interpolate
# an actual ID or reserialize the JSON (even whitespace counts toward the cap).
if (export.count(';') != 1 or not export.endswith(';') or '\\' in export
        or export.count(":'org'") != 7):
    raise SystemExit('Unexpected export.sql structure; review sizing wrapper')
query = export[:-1].replace(":'org'", 'measure_org.id')

# Materialize only sizes, not manifests. Include the final LF from psql -At.
print(f"""-- Isolated offline restore only. PostgreSQL 12+.
BEGIN READ ONLY;
SET LOCAL client_encoding = 'UTF8';
SET LOCAL statement_timeout = '5min';
WITH sizes AS MATERIALIZED (
    SELECT row_number() OVER (ORDER BY measure_org.id COLLATE "C") AS org_number,
           octet_length(convert_to((
{query}
           )::text, 'UTF8'))::bigint + 1 AS export_bytes
    FROM orgs AS measure_org
)
SELECT org_number, export_bytes, 8388608 - export_bytes AS remaining_bytes,
       export_bytes > 8388608 AS over_limit
FROM sizes
ORDER BY org_number;
ROLLBACK;""")
