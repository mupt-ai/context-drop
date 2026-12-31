-- Approved isolated legacy restore only. No identifiers or content in results.
BEGIN READ ONLY;
SET LOCAL statement_timeout = '60s';
WITH people AS (
  SELECT m.org, m.user_id AS id FROM org_members m JOIN users u ON u.id=m.user_id
), rosters AS (
  SELECT n.org, n.member, count(g.member)>0 AND count(g.member)=count(p.id) AS eligible
  FROM names n LEFT JOIN group_members g ON g.org=n.org AND g.group_id=n.member
  LEFT JOIN people p ON p.org=n.org AND p.id=g.member
  WHERE left(n.member,6)='group_'
  GROUP BY n.org,n.member
), hires AS (
  SELECT e.org, (CASE WHEN coalesce(h->>'session','')='' AND h->>'name'=k AND k<>''
            THEN 'pi-' || left(encode(sha256(convert_to('pi:agents/' || e.org || '/' || k, 'UTF8')), 'hex'),8)
            ELSE h->>'session' END) ~ '^pi-[a-f0-9]{8}$' AS candidate,
         nullif(trim(h->>'model'),'') IS NULL AS missing_model,
         octet_length(h->>'prompt')>16384 AS oversized
  FROM extension_state e
  CROSS JOIN LATERAL jsonb_each(nullif(e.data::jsonb->'agents','null')) a(k,h)
  WHERE e.name='agents'
), sends AS (
  -- Match export.sql's web DM and ordered metadata filters, not importer validation.
  SELECT m.org, files.n,
    w.message_id IS NOT NULL AND s.id IS NOT NULL AND r.id IS NOT NULL
    AND m.kind='send' AND m.human AND m.sender_kind='person' AND m.recipient_kind='person'
    AND m.reader=m.sender AND m.other_reader=m.recipient
    AND m.error_code='' AND m.error='' AND m.answer=''
    AND coalesce(nullif(w.metadata::jsonb,'null'),'[]')=coalesce(files.metadata,'[]')
    AND NOT coalesce(files.invalid,false) AS eligible
  FROM messages m LEFT JOIN web_messages w ON w.org=m.org AND w.message_id=m.id
  LEFT JOIN people s ON s.org=m.org AND s.id=m.sender
  LEFT JOIN people r ON r.org=m.org AND r.id=m.recipient
  CROSS JOIN LATERAL (
    SELECT count(*) AS n, jsonb_agg(f-'data'::text ORDER BY pos) AS metadata,
           bool_or(NOT (f ?& ARRAY['name','size','data']) OR (f->>'size')::int NOT BETWEEN 1 AND 524288) AS invalid
    FROM jsonb_array_elements(nullif(w.payload::jsonb,'null')) WITH ORDINALITY a(f,pos)
  ) files
)
SELECT row_number() OVER (ORDER BY o.id COLLATE "C") AS org_number,
  coalesce(m.n,0) AS memberships, coalesce(p.n,0) AS people,
  coalesce(m.n,0)-coalesce(p.n,0) AS unresolved_memberships,
  coalesce(g.n,0) AS groups_total, coalesce(g.ok,0) AS groups_for_owner_review,
  coalesce(g.n-g.ok,0) AS groups_excluded,
  coalesce(h.n,0) AS hires_total, coalesce(h.ok,0) AS hires_for_owner_review,
  coalesce(h.n-h.ok,0) AS hires_excluded, coalesce(h.missing,0) AS missing_models,
  coalesce(h.large,0) AS oversized_prompts,
  coalesce(j.n,0) AS journal_rows_not_restored_as_memory,
  coalesce(b.n,0) AS machines_not_imported,
  coalesce(d.n,0) AS messages_total, coalesce(d.ok,0) AS messages_for_review,
  coalesce(d.n-d.ok,0) AS messages_excluded,
  coalesce(d.kept,0) AS attachments_for_review, coalesce(d.lost,0) AS attachments_excluded
FROM orgs o
LEFT JOIN (SELECT org,count(*) n FROM org_members GROUP BY org) m ON m.org=o.id
LEFT JOIN (SELECT org,count(*) n FROM people GROUP BY org) p ON p.org=o.id
LEFT JOIN (SELECT org,count(*) n,count(*) FILTER (WHERE eligible) ok FROM rosters GROUP BY org) g ON g.org=o.id
LEFT JOIN (SELECT org,count(*) n,count(*) FILTER (WHERE candidate) ok,
                  count(*) FILTER (WHERE candidate AND missing_model) missing,
                  count(*) FILTER (WHERE candidate AND oversized) large
           FROM hires GROUP BY org) h ON h.org=o.id
LEFT JOIN (SELECT org,count(*) n FROM extension_log WHERE name LIKE 'agents-log/%' GROUP BY org) j ON j.org=o.id
LEFT JOIN (SELECT org,count(*) n FROM machines GROUP BY org) b ON b.org=o.id
LEFT JOIN (SELECT org,count(*) n,count(*) FILTER (WHERE eligible) ok,
                  sum(n) FILTER (WHERE eligible) kept,sum(n) FILTER (WHERE eligible IS NOT TRUE) lost
           FROM sends GROUP BY org) d ON d.org=o.id
ORDER BY org_number;
ROLLBACK;
