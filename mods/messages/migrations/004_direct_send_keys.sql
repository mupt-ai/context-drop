-- The schema is already organization-scoped. Within it the legacy request ID
-- is private to the sender and direct recipient pair.
CREATE TABLE direct_send_keys (
    sender text NOT NULL,
    recipient text NOT NULL,
    client_id text NOT NULL CHECK (client_id ~ '^[a-f0-9]{32}$'),
    message_id uuid NOT NULL REFERENCES messages(id),
    PRIMARY KEY (sender, recipient, client_id)
);

CREATE FUNCTION send_direct_once(request jsonb) RETURNS SETOF jsonb LANGUAGE plpgsql VOLATILE AS $$
DECLARE
    mail messages%ROWTYPE;
    payload uuid;
    created boolean;
BEGIN
    -- Take the cursor writer lock before reading. The SELECT after this wait
    -- gets a fresh snapshot, so it sees a concurrent winner's committed key.
    PERFORM pg_advisory_xact_lock('messages'::regclass::bigint);
    SELECT m.* INTO mail FROM direct_send_keys k JOIN messages m ON m.id = k.message_id
    WHERE k.sender = request->>'caller' AND k.recipient = request->>'to'
      AND k.client_id = request->>'client_id';
    created := NOT FOUND;
    IF created THEN
        IF request ? 'payload' THEN
            INSERT INTO message_payloads (files) VALUES (request->'payload') RETURNING id INTO payload;
        END IF;
        INSERT INTO messages (kind, "from", invoker, "to", body, attachments, payload_id)
        VALUES ('send', request->>'caller', request->>'invoker', request->>'to', request->>'body',
                request->'attachments', payload)
        RETURNING * INTO mail;
        INSERT INTO direct_send_keys (sender, recipient, client_id, message_id)
        VALUES (mail."from", mail."to", request->>'client_id', mail.id);
    ELSIF mail.body IS DISTINCT FROM request->>'body'
       OR mail.attachments IS DISTINCT FROM request->'attachments'
       OR (SELECT files FROM message_payloads WHERE id = mail.payload_id) IS DISTINCT FROM request->'payload' THEN
        RETURN; -- Same key, different content.
    END IF;
    RETURN NEXT jsonb_build_object('created', created, 'message', to_jsonb(mail) - 'seq' - 'payload_id');
END
$$;
