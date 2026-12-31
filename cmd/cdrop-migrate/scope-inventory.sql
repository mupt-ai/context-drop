-- Approved isolated legacy restore only, with a read-only role. Never production.
-- One counts-only row across all orgs. A journal is one (org, log name).
-- Scope syntax (legacy/services/server/hires/scope.go) does not establish
-- participants, ownership, or eligibility for archival or memory restoration.
BEGIN READ ONLY;
SET LOCAL statement_timeout = '60s';
WITH journals AS (
  SELECT org, name, count(*) AS n
  FROM extension_log
  WHERE name LIKE 'agents-log/%'
  GROUP BY org, name
), classified AS (
  SELECT n, CASE
    WHEN name COLLATE "C" ~ '^agents-log/[^/]+/pi-[0-9a-f]{8}/scope/org$' THEN 'shared'
    WHEN name COLLATE "C" ~ '^agents-log/[^/]+/pi-[0-9a-f]{8}/scope/[0-9a-f]{64}$' THEN 'isolated'
    WHEN name COLLATE "C" ~ '^agents-log/[^/]+/scope/[0-9a-f]{64}$' THEN 'isolated'
    WHEN name COLLATE "C" ~ '^agents-log/[^/]+/scope/org$' THEN 'shared'
    ELSE 'unclassified' -- includes pre-scope logs and malformed paths
  END AS kind
  FROM journals
)
SELECT count(*) AS total_journals,
       count(*) FILTER (WHERE kind='shared') AS shared_journals,
       count(*) FILTER (WHERE kind='isolated') AS isolated_journals,
       count(*) FILTER (WHERE kind='unclassified') AS unclassified_journals,
       coalesce(sum(n),0) AS total_rows,
       coalesce(sum(n) FILTER (WHERE kind='shared'),0) AS shared_rows,
       coalesce(sum(n) FILTER (WHERE kind='isolated'),0) AS isolated_rows,
       coalesce(sum(n) FILTER (WHERE kind='unclassified'),0) AS unclassified_rows
FROM classified;
COMMIT;
