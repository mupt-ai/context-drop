CREATE TABLE agents (
 id text PRIMARY KEY DEFAULT ('agent:' || gen_random_uuid()::text),
 person_id text NOT NULL,
 machine_id text NOT NULL,
 kind text NOT NULL,
 name text NOT NULL,
 launch jsonb NOT NULL,
 state text NOT NULL CHECK (state IN ('queued','starting','running','stopping','stopped','failed')),
 credential_id text,
 output text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
 updated_at timestamptz NOT NULL DEFAULT statement_timestamp()
);
CREATE INDEX pending ON agents (machine_id, person_id, created_at, id) WHERE state='queued';
