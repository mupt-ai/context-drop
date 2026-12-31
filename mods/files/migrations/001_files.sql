CREATE TABLE attachments (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name text NOT NULL CHECK (octet_length(name) BETWEEN 1 AND 255),
    owner text NOT NULL,
    recipient text NOT NULL,
    readers text[] NOT NULL CHECK (cardinality(readers) BETWEEN 1 AND 256),
    content bytea NOT NULL CHECK (octet_length(content) BETWEEN 1 AND 524288),
    sha256 text NOT NULL CHECK (length(sha256) = 64),
    created_at timestamptz NOT NULL DEFAULT statement_timestamp()
);
