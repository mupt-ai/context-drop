-- Synthetic history for an empty disposable PostgreSQL database only.
BEGIN;
CREATE TABLE public.orgs (id text PRIMARY KEY);
CREATE TABLE public.messages (
    org text NOT NULL, id text PRIMARY KEY, conv text NOT NULL,
    at bigint NOT NULL, kind text NOT NULL, sender text NOT NULL,
    sender_name text NOT NULL DEFAULT '', sender_kind text NOT NULL,
    sender_main text NOT NULL DEFAULT '', recipient text NOT NULL,
    recipient_name text NOT NULL DEFAULT '', recipient_kind text NOT NULL,
    recipient_main text NOT NULL DEFAULT '', reader text NOT NULL,
    other_reader text NOT NULL, human boolean NOT NULL,
    reply_to text NOT NULL DEFAULT '', thread text NOT NULL DEFAULT '',
    body text NOT NULL, answer text NOT NULL DEFAULT '', answer_at bigint NOT NULL DEFAULT 0,
    batch text NOT NULL DEFAULT '', batch_size integer NOT NULL DEFAULT 0,
    via text NOT NULL DEFAULT '', error_code text NOT NULL DEFAULT '',
    error text NOT NULL DEFAULT '', receipt text NOT NULL DEFAULT '', read_at bigint NOT NULL DEFAULT 0
);
CREATE TABLE public.web_messages (
    org text NOT NULL, message_id text PRIMARY KEY, metadata text NOT NULL, payload text NOT NULL
);
CREATE TABLE public.message_receipts (
    org text NOT NULL, id text PRIMARY KEY, agent text NOT NULL, body text NOT NULL,
    delivered bigint NOT NULL, sent bigint NOT NULL, check_at bigint NOT NULL DEFAULT 0,
    state text NOT NULL, slow integer NOT NULL DEFAULT 0, ext text NOT NULL DEFAULT '',
    ext_message text NOT NULL DEFAULT '', ext_conv text NOT NULL DEFAULT '', message text NOT NULL
);
CREATE TABLE public.extension_log (
    org text NOT NULL, name text NOT NULL, seq bigint NOT NULL, id text NOT NULL,
    data text NOT NULL, PRIMARY KEY (org, name, seq)
);

INSERT INTO public.orgs VALUES ('alpha'), ('beta');
INSERT INTO public.messages
    (org, id, conv, at, kind, sender, sender_kind, recipient, recipient_kind,
     reader, other_reader, human, body, receipt)
VALUES
    ('alpha', 'a1', 'dm:one:two', 1700000000001, 'send', 'one', 'person', 'two', 'person',
     'one', 'two', true, E'First line\nSecond line\twith a tab', ''),
    ('alpha', 'a2', 'group:lab', 1700000000002, 'send', 'demo', 'agent', 'lab', 'group',
     'demo', 'lab', false, 'Alpha group update', ''),
    ('beta', 'b1', 'dm:one:two', 1700000000001, 'send', 'one', 'person', 'two', 'person',
     'one', 'two', true, 'Beta only', ''),
    ('beta', 'b2', 'agent:demo', 1700000000003, 'send', 'one', 'person', 'demo', 'agent',
     'one', 'demo', true, 'Check queue', 'br1');

-- Keep JSON as text: whitespace, key order and escapes are part of history.
INSERT INTO public.web_messages VALUES
    ('alpha', 'a1', '[{ "name": "a.txt", "type": "text/plain" }]',
     '[{ "name": "a.txt", "type": "text/plain", "data": "YQ==" }]'),
    ('beta', 'b1', '[]', '[]');

-- ar1 and br2 have no corresponding message.
INSERT INTO public.message_receipts (org, id, agent, body, delivered, sent, state, message) VALUES
    ('alpha', 'ar1', 'demo', 'Missing alpha message', 0, 1700000000000, '', 'a0'),
    ('beta', 'br1', 'demo', 'Check queue', 1700000000004, 1700000000003, 'read', 'b2'),
    ('beta', 'br2', 'demo', 'Missing beta message', 0, 1700000000000, '', 'b0');

-- Pre-session, session and scoped journals share paths and sequence numbers across orgs.
INSERT INTO public.extension_log VALUES
    ('alpha', 'agents-log/demo', 1, 'j1', E'opaque|alpha\\v1\nnot JSON'),
    ('alpha', 'agents-log/demo/pi-1234abcd', 1, 'j2', '{ "z": 1, "a": "alpha\nline" }'),
    ('alpha', 'agents-log/demo/pi-1234abcd', 2, 'j3', 'second entry'),
    ('alpha', 'agents-log/demo/pi-1234abcd/scope/org', 1, 'j4', 'alpha scope'),
    ('beta', 'agents-log/demo', 1, 'j1', 'opaque|beta'),
    ('beta', 'agents-log/demo/pi-1234abcd', 1, 'j2', '{ "z": 2, "a": "beta" }'),
    ('beta', 'agents-log/demo/pi-1234abcd/scope/org', 1, 'j4', 'beta scope');
COMMIT;
