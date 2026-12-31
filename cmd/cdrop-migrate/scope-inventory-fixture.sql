-- Disposable local PostgreSQL only: psql -XqAt -f scope-inventory-fixture.sql
-- Expected stdout:
-- 0|0|0|0|0|0|0|0
-- 10|2|2|6|12|3|3|6
\set ON_ERROR_STOP on
SET search_path = pg_temp, pg_catalog;
CREATE TEMP TABLE extension_log (org text NOT NULL, name text NOT NULL);
\ir scope-inventory.sql

-- Repeated rows within a journal, identical paths across organizations,
-- and a table without payload columns to enforce metadata-only access.
INSERT INTO extension_log VALUES
  ('a', 'agents-log/demo/pi-1234abcd/scope/org'),
  ('a', 'agents-log/demo/pi-1234abcd/scope/org'),
  ('b', 'agents-log/demo/pi-1234abcd/scope/org'),
  ('a', 'agents-log/demo/pi-1234abcd/scope/' || repeat('a0',32)),
  ('a', 'agents-log/demo/pi-1234abcd/scope/' || repeat('a0',32)),
  ('a', 'agents-log/demo/pi-1234abcd'),
  ('a', 'agents-log/demo/scope/' || repeat('0',64)),
  ('a', 'agents-log/demo/pi-1234abcd/scope/' || repeat('A',64)),
  ('a', 'agents-log/demo/pi-1234abcd/scope/' || repeat('a',63)),
  ('a', 'agents-log/demo/pi-1234abcd/scope/org/extra'),
  ('a', 'agents-log/demo/invalid/scope/org'),
  ('a', 'agents-log//pi-1234abcd/scope/org'),
  ('a', 'other-log/demo/pi-1234abcd/scope/org');
\ir scope-inventory.sql
