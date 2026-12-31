-- Run only against an approved isolated restore of the legacy DB, never production.
-- psql -X -v ON_ERROR_STOP=1 -v org=APPROVED_ORG_ID -f cmd/cdrop-migrate/inventory.sql
-- Counts only. Session format is a necessary condition, not import approval.
BEGIN READ ONLY;
SET LOCAL statement_timeout = '60s';
WITH hires AS (
  SELECT CASE WHEN coalesce(h->>'session','')='' AND h->>'name'=k AND k<>''
            THEN 'pi-' || left(encode(sha256(convert_to('pi:agents/' || e.org || '/' || k, 'UTF8')), 'hex'),8)
            ELSE h->>'session' END AS session, h->>'model' AS model,
         octet_length(coalesce(h->>'prompt','')) AS prompt_bytes
  FROM extension_state e
  CROSS JOIN LATERAL jsonb_each(nullif(e.data::jsonb->'agents','null'::jsonb)) a(k,h)
  WHERE e.org=:'org' AND e.name='agents'
), inventory AS (
  SELECT count(*) AS hires_total,
    count(*) FILTER (WHERE session ~ '^pi-[a-f0-9]{8}$') AS hires_for_owner_review,
    count(*) FILTER (WHERE session IS NULL OR session !~ '^pi-[a-f0-9]{8}$') AS hires_excluded,
    count(*) FILTER (WHERE session ~ '^pi-[a-f0-9]{8}$' AND nullif(trim(model),'') IS NULL) AS missing_models,
    count(*) FILTER (WHERE session ~ '^pi-[a-f0-9]{8}$' AND prompt_bytes>16384) AS oversized_prompts
  FROM hires
)
SELECT EXISTS(SELECT FROM orgs WHERE id=:'org') AS org_exists,
  (SELECT count(*) FROM org_members WHERE org=:'org') AS memberships,
  inventory.*,
  (SELECT count(*) FROM extension_log WHERE org=:'org' AND name LIKE 'agents-log/%') AS journal_rows_not_restored_as_memory,
  (SELECT count(*) FROM machines WHERE org=:'org') AS machines_to_review,
  (SELECT count(*) FROM messages WHERE org=:'org') AS messages_before_filtering
FROM inventory;
ROLLBACK;
