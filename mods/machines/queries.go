package machines

import _ "embed"

//go:embed migrations/001_machines.sql
var initial string

// Migrations is append-only.
func Migrations() []string { return []string{initial} }

// Statements keeps authorization predicates in the same statement as each write.
func Statements() map[string]string {
	const record = `to_jsonb(machines) || jsonb_build_object('online',
    revoked_at IS NULL AND last_seen_at IS NOT NULL AND
    last_seen_at > statement_timestamp() - interval '90 seconds')`
	const byID = `id = ($1::jsonb->>'id')::uuid`
	const owned = `owner_id = $1::jsonb->>'owner_id'`
	return map[string]string{
		"credential": "SELECT to_jsonb(machines) FROM machines WHERE " + byID,
		"register": `INSERT INTO machines (owner_id, name)
 VALUES ($1::jsonb->>'owner_id', $1::jsonb->>'name') RETURNING ` + record,
		"device": `INSERT INTO machines (id, owner_id, name)
 VALUES (($1::jsonb->>'id')::uuid, $1::jsonb->>'owner_id', $1::jsonb->>'name')
 ON CONFLICT (id) DO UPDATE SET id = excluded.id
 WHERE machines.owner_id = excluded.owner_id AND machines.revoked_at IS NULL
 RETURNING ` + record,
		"heartbeat": `UPDATE machines SET last_seen_at = greatest(last_seen_at, statement_timestamp())
 WHERE revoked_at IS NULL AND ` + byID + ` RETURNING ` + record,
		"self": `SELECT ` + record + ` FROM machines WHERE revoked_at IS NULL AND ` + byID,
		"get":  `SELECT ` + record + ` FROM machines WHERE ` + owned + ` AND ` + byID,
		"list": `SELECT ` + record + ` FROM machines WHERE ` + owned + `
 AND (NOT ($1::jsonb ? 'after') OR id > ($1::jsonb->>'after')::uuid)
 ORDER BY id LIMIT ($1::jsonb->>'limit')::int`,
		"rename": `UPDATE machines SET name = $1::jsonb->>'name'
 WHERE revoked_at IS NULL AND ` + owned + ` AND ` + byID + ` RETURNING ` + record,
		"revoke": `UPDATE machines SET revoked_at = coalesce(revoked_at, statement_timestamp())
 WHERE ` + owned + ` AND ` + byID + ` RETURNING ` + record,
	}
}
