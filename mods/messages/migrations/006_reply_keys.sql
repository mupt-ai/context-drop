-- Keep the same directional unique index and function entry point so even
-- older direct-send writers cannot replay a reply as an ordinary send.
ALTER TABLE messages DROP CONSTRAINT messages_check2,
    ADD CONSTRAINT messages_client_id_check CHECK (
        client_id IS NULL OR (kind IN ('send', 'reply') AND client_id ~ '^[a-f0-9]{32}$')
    );

CREATE OR REPLACE FUNCTION send_direct_once(request jsonb) RETURNS SETOF jsonb LANGUAGE plpgsql VOLATILE AS $$
DECLARE
    parent messages%ROWTYPE;
    mail messages%ROWTYPE;
    recipient text := request->>'to';
    payload uuid;
    created boolean;
BEGIN
    PERFORM pg_advisory_xact_lock('messages'::regclass::bigint);
    IF request ? 'id' THEN
        SELECT * INTO parent FROM messages
        WHERE id = (request->>'id')::uuid AND "to" = request->>'caller';
        IF NOT FOUND THEN
            RETURN NEXT '{"unavailable":true}'::jsonb;
            RETURN;
        END IF;
        recipient := parent."from";
    END IF;

    SELECT * INTO mail FROM messages
    WHERE "from" = request->>'caller' AND "to" = recipient AND client_id = request->>'client_id';
    created := NOT FOUND;
    IF created THEN
        -- Replays do not spend a slot, even if the last slot is gone.
        IF parent.id IS NOT NULL THEN
            UPDATE messages SET reply_count = reply_count + 1
            WHERE id = parent.id AND "to" = request->>'caller'
              AND depth < 16 AND (NOT reply_bounded OR reply_count < max_replies);
            IF NOT FOUND THEN
                RETURN NEXT '{"unavailable":true}'::jsonb;
                RETURN;
            END IF;
        END IF;
        IF request ? 'payload' THEN
            INSERT INTO message_payloads (files) VALUES (request->'payload') RETURNING id INTO payload;
        END IF;
        INSERT INTO messages (kind, "from", invoker, "to", body, attachments, payload_id, client_id,
                              parent_id, depth, max_replies)
        VALUES (CASE WHEN parent.id IS NULL THEN 'send' ELSE 'reply' END,
                request->>'caller', request->>'invoker', recipient, request->>'body',
                request->'attachments', payload, request->>'client_id', parent.id,
                coalesce(parent.depth + 1, 0), CASE WHEN parent.depth = 15 THEN 0 ELSE 1 END)
        RETURNING * INTO mail;
    ELSIF mail.parent_id IS DISTINCT FROM parent.id
       OR mail.body IS DISTINCT FROM request->>'body'
       OR mail.attachments IS DISTINCT FROM request->'attachments'
       OR (SELECT files FROM message_payloads WHERE id = mail.payload_id) IS DISTINCT FROM request->'payload' THEN
        RETURN;
    END IF;
    RETURN NEXT jsonb_build_object('created', created, 'message', to_jsonb(mail) - 'seq' - 'payload_id' - 'client_id');
EXCEPTION WHEN serialization_failure THEN
    -- A repeatable-read snapshot may predate a concurrent parent update.
    RETURN NEXT '{"retry":true}'::jsonb;
END
$$;
