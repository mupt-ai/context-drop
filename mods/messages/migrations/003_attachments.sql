-- A send stores bytes once, even for a group. Only a participant's message
-- copy grants access; neither payload IDs nor bytes belong in mailbox pages.
CREATE TABLE message_payloads (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    files jsonb NOT NULL CHECK (jsonb_array_length(files) BETWEEN 1 AND 4)
);
ALTER TABLE messages
    ADD COLUMN attachments jsonb,
    ADD COLUMN payload_id uuid REFERENCES message_payloads(id),
    ADD CHECK ((attachments IS NULL) = (payload_id IS NULL));
