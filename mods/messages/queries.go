package messages

import _ "embed"

//go:embed migrations/001_messages.sql
var initial string

//go:embed migrations/002_cursor_order.sql
var cursorOrder string

//go:embed migrations/003_attachments.sql
var attachments string

//go:embed migrations/004_direct_send_keys.sql
var directSendKeys string

//go:embed migrations/005_ordinary_followups.sql
var ordinaryFollowups string

func Migrations() []string {
	return []string{initial, cursorOrder, attachments, directSendKeys, ordinaryFollowups}
}

// Statements run in the namespace and schema chosen by storage.
// Do not expose seq, payload_id or client_id in message results.
func Statements() map[string]string {
	const incoming = `"to" = ($1::jsonb->>'caller')`
	const participant = `(` + incoming + ` OR "from" = ($1::jsonb->>'caller'))`
	after := func(visible string) string {
		return ` AND (($1::jsonb->>'after') = '' OR seq > (
 SELECT seq FROM messages WHERE id = nullif($1::jsonb->>'after','')::uuid AND ` + visible + `))
 ORDER BY seq LIMIT ($1::jsonb->>'limit')::int`
	}
	return map[string]string{
		"download": `SELECT jsonb_build_object(
    'name', attachments -> ($1::jsonb->>'index')::int ->> 'name',
    'data', files ->> ($1::jsonb->>'index')::int)
 FROM messages JOIN message_payloads p ON p.id = payload_id
 WHERE messages.id = ($1::jsonb->>'id')::uuid AND ` + participant + `
   AND ($1::jsonb->>'index')::int BETWEEN 0 AND jsonb_array_length(files)-1`,
		"send_once": `SELECT send_direct_once($1::jsonb)`,
		"create": `WITH payload AS (
    INSERT INTO message_payloads (files)
    SELECT $1::jsonb->'payload' WHERE $1::jsonb ? 'payload' RETURNING id
 ), copies AS (
    INSERT INTO messages (kind, "from", invoker, "to", body, max_replies, reply_bounded, attachments, payload_id)
    SELECT $1::jsonb->>'kind', $1::jsonb->>'caller', $1::jsonb->>'invoker',
           recipient, $1::jsonb->>'body', ($1::jsonb->>'max_replies')::int, $1::jsonb->>'kind' = 'ask',
           $1::jsonb->'attachments', (SELECT id FROM payload)
    FROM jsonb_array_elements_text($1::jsonb->'recipients') WITH ORDINALITY AS r(recipient, pos)
    ORDER BY pos RETURNING *
 ) SELECT to_jsonb(c) - 'seq' - 'payload_id' - 'client_id' FROM copies c ORDER BY seq`,
		// PostgreSQL rechecks the predicate after waiting for concurrent updates.
		"reply": `WITH parent AS (
    UPDATE messages SET reply_count = reply_count + 1
    WHERE id = ($1::jsonb->>'id')::uuid AND ` + incoming + `
      AND depth < 16 AND ((NOT reply_bounded AND kind <> 'ask') OR reply_count < max_replies)
    RETURNING id, "from", "to", depth, (reply_bounded OR kind = 'ask') AS bounded
 ), payload AS (
    INSERT INTO message_payloads (files)
    SELECT $1::jsonb->'payload' FROM parent WHERE $1::jsonb ? 'payload' RETURNING id
 )
 INSERT INTO messages (kind, "from", invoker, "to", body, parent_id, depth, max_replies, reply_bounded, attachments, payload_id)
 SELECT 'reply', "to", $1::jsonb->>'invoker', "from", $1::jsonb->>'body',
        id, depth + 1, CASE WHEN depth = 15 THEN 0 ELSE 1 END, bounded,
        $1::jsonb->'attachments', (SELECT id FROM payload)
 FROM parent RETURNING to_jsonb(messages) - 'seq' - 'payload_id' - 'client_id'`,
		"list": `SELECT to_jsonb(m) - 'seq' - 'payload_id' - 'client_id' FROM messages m WHERE ` + participant + after(participant),
		"read": `UPDATE messages SET
    delivered_at = coalesce(delivered_at, statement_timestamp()),
    read_at = coalesce(read_at, greatest(delivered_at, statement_timestamp()))
 WHERE id = ($1::jsonb->>'id')::uuid AND ` + incoming + `
 RETURNING to_jsonb(messages) - 'seq' - 'payload_id' - 'client_id'`,
		// Lock in page order. Already delivered rows remain visible until read.
		"inbox": `WITH page AS (
    SELECT id FROM messages WHERE read_at IS NULL AND ` + incoming + after(incoming) + ` FOR UPDATE
 ), delivered AS (
    UPDATE messages m SET delivered_at = coalesce(m.delivered_at, statement_timestamp())
    FROM page WHERE m.id = page.id RETURNING m.*
 ) SELECT to_jsonb(d) - 'seq' - 'payload_id' - 'client_id' FROM delivered d ORDER BY seq`,
	}
}
