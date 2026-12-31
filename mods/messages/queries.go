package messages

import _ "embed"

//go:embed migrations/001_messages.sql
var initial string

//go:embed migrations/002_cursor_order.sql
var cursorOrder string

func Migrations() []string { return []string{initial, cursorOrder} }

// Statements run in the namespace and schema chosen by storage.
// Never expose seq, including through cursors belonging to other mailboxes.
func Statements() map[string]string {
	const incoming = `"to" = ($1::jsonb->>'caller')`
	const participant = `(` + incoming + ` OR "from" = ($1::jsonb->>'caller'))`
	after := func(visible string) string {
		return ` AND (($1::jsonb->>'after') = '' OR seq > (
 SELECT seq FROM messages WHERE id = nullif($1::jsonb->>'after','')::uuid AND ` + visible + `))
 ORDER BY seq LIMIT ($1::jsonb->>'limit')::int`
	}
	return map[string]string{
		"create": `WITH copies AS (
    INSERT INTO messages (kind, "from", invoker, "to", body, max_replies)
    SELECT $1::jsonb->>'kind', $1::jsonb->>'caller', $1::jsonb->>'invoker',
           recipient, $1::jsonb->>'body', ($1::jsonb->>'max_replies')::int
    FROM jsonb_array_elements_text($1::jsonb->'recipients') WITH ORDINALITY AS r(recipient, pos)
    ORDER BY pos RETURNING *
 ) SELECT to_jsonb(c) - 'seq' FROM copies c ORDER BY seq`,
		// PostgreSQL rechecks the predicate after waiting for concurrent updates.
		"reply": `WITH parent AS (
    UPDATE messages SET reply_count = reply_count + 1
    WHERE id = ($1::jsonb->>'id')::uuid AND ` + incoming + `
      AND reply_count < max_replies AND depth < 16
    RETURNING id, "from", "to", depth
 )
 INSERT INTO messages (kind, "from", invoker, "to", body, parent_id, depth, max_replies)
 SELECT 'reply', "to", $1::jsonb->>'invoker', "from", $1::jsonb->>'body',
        id, depth + 1, CASE WHEN depth = 15 THEN 0 ELSE 1 END
 FROM parent RETURNING to_jsonb(messages) - 'seq'`,
		"list": `SELECT to_jsonb(m) - 'seq' FROM messages m WHERE ` + participant + after(participant),
		"read": `UPDATE messages SET
    delivered_at = coalesce(delivered_at, statement_timestamp()),
    read_at = coalesce(read_at, greatest(delivered_at, statement_timestamp()))
 WHERE id = ($1::jsonb->>'id')::uuid AND ` + incoming + `
 RETURNING to_jsonb(messages) - 'seq'`,
		// Lock in page order. Already delivered rows remain visible until read.
		"inbox": `WITH page AS (
    SELECT id FROM messages WHERE read_at IS NULL AND ` + incoming + after(incoming) + ` FOR UPDATE
 ), delivered AS (
    UPDATE messages m SET delivered_at = coalesce(m.delivered_at, statement_timestamp())
    FROM page WHERE m.id = page.id RETURNING m.*
 ) SELECT to_jsonb(d) - 'seq' FROM delivered d ORDER BY seq`,
	}
}
