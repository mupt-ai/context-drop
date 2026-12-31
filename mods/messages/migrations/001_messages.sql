CREATE TABLE messages (
    seq bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind text NOT NULL CHECK (kind IN ('send','ask','reply')),
    "from" text NOT NULL,
    invoker text NOT NULL,
    "to" text NOT NULL,
    body text NOT NULL,
    parent_id uuid REFERENCES messages(id),
    depth int NOT NULL DEFAULT 0 CHECK (depth BETWEEN 0 AND 16),
    max_replies int NOT NULL DEFAULT 1 CHECK (max_replies BETWEEN 0 AND 16),
    reply_count int NOT NULL DEFAULT 0 CHECK (reply_count BETWEEN 0 AND max_replies),
    created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    delivered_at timestamptz,
    read_at timestamptz
);
CREATE INDEX messages_sent ON messages ("from", seq);
CREATE INDEX messages_received ON messages ("to", seq);
CREATE INDEX messages_unread ON messages ("to", seq) WHERE read_at IS NULL;
