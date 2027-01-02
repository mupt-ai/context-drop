-- Store links only for new ordinary group sends. Existing mail needs no rewrite or backfill.
CREATE TABLE group_send_copies (
    message_id uuid PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
    batch_id uuid NOT NULL
);
CREATE INDEX group_send_copies_batch_idx ON group_send_copies (batch_id);
