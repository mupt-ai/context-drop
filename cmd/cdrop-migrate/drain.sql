-- Approved isolated legacy PostgreSQL restore only. One global counts row.
BEGIN READ ONLY;
SET LOCAL statement_timeout = '60s';
WITH states AS (
  SELECT data::jsonb AS doc FROM extension_state WHERE name = 'agents'
), hires AS (
  SELECT h FROM states CROSS JOIN LATERAL jsonb_each(doc->'agents') AS a(k,h)
), queues AS (
  SELECT count(*) AS hires_checked,
    count(*) FILTER (WHERE jsonb_typeof(h) <> 'object') AS invalid_hires,
    coalesce(sum(jsonb_array_length(h->'pending')), 0) AS unfinished_jobs,
    count(*) FILTER (WHERE coalesce(h->>'turn','') <> '') AS hires_with_turn,
    count(*) FILTER (WHERE coalesce(h->>'unsettled','') <> '') AS hires_unsettled
  FROM hires
)
SELECT (SELECT count(*) FROM states) AS agent_state_rows,
  (SELECT count(*) FROM states WHERE jsonb_typeof(doc) <> 'object') AS invalid_states,
  queues.*,
  (SELECT count(*) FROM relay WHERE NOT done) AS unfinished_relay_calls,
  (SELECT count(*) FROM pending_starts) AS pending_start_records,
  (SELECT count(*) FROM message_receipts WHERE state = '') AS open_receipts,
  (SELECT count(*) FROM messages WHERE receipt = 'sending') AS sending_records,
  (SELECT count(*) FROM messages WHERE kind = 'ask' AND answer_at = 0
     AND error_code = '' AND error = '') AS unanswered_ask_records
FROM queues;
ROLLBACK;
