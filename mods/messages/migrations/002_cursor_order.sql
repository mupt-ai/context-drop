-- Readers advance past every visible seq. Acquire the namespace's writer lock
-- before identity defaults run and keep it until commit or rollback. A row
-- trigger would run too late. Reads and delivery updates need no writer lock.
CREATE FUNCTION serialize_message_inserts() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(TG_RELID::bigint);
    RETURN NULL;
END
$$;

CREATE TRIGGER message_cursor_order BEFORE INSERT ON messages
    FOR EACH STATEMENT EXECUTE FUNCTION serialize_message_inserts();
