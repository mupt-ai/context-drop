CREATE TABLE accounts (
    person_id uuid PRIMARY KEY,
    email text UNIQUE NOT NULL,
    github text UNIQUE,
    google text UNIQUE,
    owner boolean NOT NULL,
    CHECK (github IS NOT NULL OR google IS NOT NULL)
);
CREATE UNIQUE INDEX first_owner ON accounts(owner) WHERE owner;

CREATE TABLE credentials (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    person_id uuid NOT NULL REFERENCES accounts,
    kind text NOT NULL CHECK (kind IN ('session','machine','key','agent')),
    label text NOT NULL,
    digest text UNIQUE NOT NULL,
    created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz
);
CREATE INDEX personal_credentials ON credentials(person_id, id);
CREATE UNIQUE INDEX machine_name ON credentials(label) WHERE kind='machine' AND revoked_at IS NULL;
CREATE VIEW metadata AS SELECT c.id, c.person_id, a.owner, c.kind, c.label,
    c.created_at, c.expires_at, c.revoked_at,
    CASE c.kind WHEN 'session' THEN 'person:' || c.person_id
                WHEN 'agent' THEN 'agent:' || c.label
                ELSE c.kind || ':' || c.id END AS identity_id
    FROM credentials c JOIN accounts a USING (person_id);

CREATE TABLE oauth (
    proof text PRIMARY KEY,
    next text NOT NULL,
    expires_at timestamptz NOT NULL DEFAULT statement_timestamp() + interval '10 minutes'
);
CREATE TABLE devices (
    code text PRIMARY KEY,
    poll text UNIQUE NOT NULL,
    machine text NOT NULL,
    person_id uuid REFERENCES accounts,
    expires_at timestamptz NOT NULL DEFAULT statement_timestamp() + interval '10 minutes'
);
CREATE INDEX oauth_expiry ON oauth(expires_at);
CREATE INDEX device_expiry ON devices(expires_at);
CREATE UNIQUE INDEX agent_id ON credentials(label) WHERE kind='agent' AND revoked_at IS NULL;
