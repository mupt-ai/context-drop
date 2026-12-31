#!/usr/bin/env bash
# Supply a disposable local PostgreSQL cluster's socket directory.
set -euo pipefail
cd "$(dirname "$0")"
[[ ${1:-} == /* && -d $1 ]] || { echo 'expected absolute socket directory' >&2; exit 2; }
actual=$(env -i PATH="$PATH" psql -XqAtw -v ON_ERROR_STOP=1 -h "$1" -p 5432 -U postgres -d postgres <<SQL
SET search_path = pg_temp, pg_catalog;
CREATE TEMP TABLE orgs(id text PRIMARY KEY);
CREATE TEMP TABLE org_members(org text,user_id text,PRIMARY KEY(org,user_id));
CREATE TEMP TABLE users(id text PRIMARY KEY,name text,email text,created_at text);
CREATE TEMP TABLE names(org text,name text,member text,PRIMARY KEY(org,name),UNIQUE(org,member));
CREATE TEMP TABLE group_members(org text,group_id text,member text,PRIMARY KEY(org,group_id,member));
CREATE TEMP TABLE extension_state(org text,name text,data text);
CREATE TEMP TABLE extension_log(org text,name text);
CREATE TEMP TABLE machines(org text);
CREATE TEMP TABLE messages(org text,id text PRIMARY KEY,sender text,recipient text,reader text,other_reader text,
  body text,at bigint,read_at bigint,reply_to text,thread text,
  kind text DEFAULT 'send',human boolean DEFAULT true,sender_kind text DEFAULT 'person',
  recipient_kind text DEFAULT 'person',error_code text DEFAULT '',error text DEFAULT '',answer text DEFAULT '');
CREATE TEMP TABLE web_messages(org text,message_id text PRIMARY KEY,metadata text,payload text);
INSERT INTO orgs VALUES ('c'),('b'),('a');
INSERT INTO users(id) VALUES ('one'),('two');
INSERT INTO org_members VALUES ('a','one'),('a','two'),('a','missing'),('b','one');
INSERT INTO names VALUES ('a','team','group_x'),('a','empty','group_empty'),('b','team','group_x'),('a','alias','one');
INSERT INTO group_members VALUES ('a','group_x','two'),('b','group_x','one'),('b','group_x','two');
INSERT INTO extension_state VALUES ('a','agents',jsonb_build_object('agents',jsonb_build_object(
  'ok',jsonb_build_object('session','pi-0123abcd','prompt',repeat('x',16385)), 'old','{}'::jsonb))::text);
INSERT INTO extension_log VALUES ('a','agents-log/old'),('a','agents-log/ok'),('b','unrelated');
INSERT INTO machines VALUES ('b');
INSERT INTO messages(org,id,sender,recipient,reader,other_reader) VALUES
  ('a','good','one','two','one','two'),('a','bad','one','two','one','two'),
  ('a','nonweb','one','two','one','two'),('b','foreign','one','two','one','two'),
  ('a','plain','one','two','one','two'),('a','reordered','one','two','one','two'),
  ('a','large','one','two','one','two');
INSERT INTO web_messages VALUES
  ('a','plain','null','null'),
  ('a','good','[{"name":"f","size":1},{"name":"g","size":1}]',
    '[{"name":"f","size":1,"data":"eA=="},{"name":"g","size":1,"data":"eQ=="}]'),
  ('a','reordered','[{"name":"g","size":1},{"name":"f","size":1}]',
    '[{"name":"f","size":1,"data":"eA=="},{"name":"g","size":1,"data":"eQ=="}]'),
  ('a','large','[{"name":"f","size":524289}]','[{"name":"f","size":524289,"data":"eA=="}]'),
  ('a','bad','[]','[{"name":"f","size":1,"data":"eA=="}]'),('b','foreign','[]','[]');
-- Check the same fixture against the real export, without printing its contents.
\set org a
CREATE TEMP TABLE exported(doc) AS
$(<export.sql)
SELECT json_array_length(d->'people'),json_array_length(d->'groups'),x->>'groups',
       json_array_length(d->'hires'),x->>'hires',x->>'hire_log_entries',
       json_array_length(d->'messages'),x->>'messages',
       (SELECT sum(jsonb_array_length(nullif(m->'files','null'::jsonb)))
        FROM jsonb_array_elements((d->'messages')::jsonb) m)
FROM (SELECT doc->'domains' d,doc->'excluded' x FROM exported) e;
\i inventory-all.sql
SQL
)
diff -u - <(printf '%s\n' "$actual") <<'EXPECTED'
2|1|1|1|1|2|2|4|2
1|3|2|1|2|1|1|2|1|1|1|1|2|0|6|2|4|2|4
2|1|1|0|1|0|1|0|0|0|0|0|0|1|1|0|1|0|0
3|0|0|0|0|0|0|0|0|0|0|0|0|0|0|0|0|0|0
EXPECTED
