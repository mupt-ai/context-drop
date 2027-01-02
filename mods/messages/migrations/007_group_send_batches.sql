-- The private cohort travels with its copy. Old rows have no batch.
ALTER TABLE messages ADD COLUMN group_batch_id uuid;
CREATE INDEX messages_group_batch ON messages ("from", group_batch_id, seq)
    WHERE group_batch_id IS NOT NULL;
