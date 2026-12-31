CREATE TABLE hires (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner text NOT NULL,
    delegate text NOT NULL DEFAULT '',
    name text NOT NULL,
    model text NOT NULL,
    instructions text NOT NULL,
    state text NOT NULL DEFAULT 'active' CHECK (state IN ('active','paused','fired')),
    submitted bigint NOT NULL DEFAULT 0,
    finished bigint NOT NULL DEFAULT 0 CHECK (finished BETWEEN 0 AND submitted),
    memory text NOT NULL DEFAULT '',
    revision bigint NOT NULL DEFAULT 0,
    lease uuid,
    expires_at timestamptz,
    CHECK ((lease IS NULL) = (expires_at IS NULL))
);
CREATE INDEX hires_owner ON hires(owner,id);
CREATE INDEX hires_delegate ON hires(delegate,id);

CREATE TABLE turns (
    id uuid REFERENCES hires(id),
    sequence bigint,
    sender text NOT NULL,
    text text NOT NULL,
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued','completed','failed')),
    reply text,
    PRIMARY KEY (id, sequence)
);
