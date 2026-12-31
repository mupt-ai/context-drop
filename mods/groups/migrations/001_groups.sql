CREATE TABLE groups (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name text NOT NULL,
    owner text NOT NULL,
    members text[] NOT NULL,
    CHECK (owner = ANY(members) AND cardinality(members) BETWEEN 1 AND 256)
);
CREATE INDEX groups_members ON groups USING gin (members);
