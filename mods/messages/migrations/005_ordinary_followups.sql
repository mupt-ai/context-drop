-- Keep the existing max_replies column for bounded asks and for compatibility
-- with imported messages. Ordinary threads do not spend a reply budget.
ALTER TABLE messages ADD COLUMN reply_bounded boolean NOT NULL DEFAULT false;

WITH RECURSIVE ask_threads AS (
    SELECT id, depth FROM messages WHERE kind = 'ask'
    UNION ALL
    SELECT m.id, m.depth FROM messages m JOIN ask_threads t ON m.parent_id = t.id
    WHERE m.depth > t.depth
)
UPDATE messages SET reply_bounded = true WHERE id IN (SELECT id FROM ask_threads);

ALTER TABLE messages DROP CONSTRAINT messages_check,
    ADD CONSTRAINT messages_reply_count_check CHECK (
        reply_count >= 0 AND (NOT reply_bounded OR reply_count <= max_replies)
    );

-- Old replicas can still insert messages after the migration. Derive the
-- policy in storage so they cannot leave an ask descendant unbounded.
CREATE FUNCTION set_message_reply_policy() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.reply_bounded := NEW.kind = 'ask' OR COALESCE((
        SELECT p.reply_bounded FROM messages p WHERE p.id = NEW.parent_id
    ), false);
    RETURN NEW;
END
$$;

CREATE TRIGGER message_reply_policy BEFORE INSERT ON messages
    FOR EACH ROW WHEN (NEW.kind IN ('ask', 'reply')) EXECUTE FUNCTION set_message_reply_policy();
