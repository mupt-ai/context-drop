-- The schema is already organization-scoped. Within it the legacy request ID
-- is private to the sender and direct recipient pair.
ALTER TABLE messages ADD COLUMN client_id text
    CHECK (client_id IS NULL OR (kind = 'send' AND client_id ~ '^[a-f0-9]{32}$'));
CREATE UNIQUE INDEX messages_direct_send_key ON messages ("from", "to", client_id)
    WHERE client_id IS NOT NULL;

CREATE FUNCTION send_direct_once(request jsonb) RETURNS SETOF jsonb LANGUAGE plpgsql VOLATILE AS $$
DECLARE
    mail messages%ROWTYPE;
    payload uuid;
    created boolean;
BEGIN
    -- Take the cursor writer lock before reading. Under READ COMMITTED the
    -- SELECT after the wait sees the winner. With an older snapshot, the
    -- unique index blocks duplicate creation and the caller retries the query.
    PERFORM pg_advisory_xact_lock('messages'::regclass::bigint);
    SELECT * INTO mail FROM messages
    WHERE "from" = request->>'caller' AND "to" = request->>'to'
      AND client_id = request->>'client_id';
    created := NOT FOUND;
    IF created THEN
        IF request ? 'payload' THEN
            INSERT INTO message_payloads (files) VALUES (request->'payload') RETURNING id INTO payload;
        END IF;
        INSERT INTO messages (kind, "from", invoker, "to", body, attachments, payload_id, client_id)
        VALUES ('send', request->>'caller', request->>'invoker', request->>'to', request->>'body',
                request->'attachments', payload, request->>'client_id')
        RETURNING * INTO mail;
    ELSIF mail.body IS DISTINCT FROM request->>'body'
       OR mail.attachments IS DISTINCT FROM request->'attachments'
       OR (SELECT files FROM message_payloads WHERE id = mail.payload_id) IS DISTINCT FROM request->'payload' THEN
        RETURN; -- Same key, different content.
    END IF;
    RETURN NEXT jsonb_build_object('created', created, 'message', to_jsonb(mail) - 'seq' - 'payload_id' - 'client_id');
END
$$;
