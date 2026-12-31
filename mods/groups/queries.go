package groups

import _ "embed"

//go:embed migrations/001_groups.sql
var initial string

func Migrations() []string { return []string{initial} }

func Statements() map[string]string {
	const member = `members @> ARRAY[$1::jsonb->>'caller']`
	const target = `id = ($1::jsonb->>'id')::uuid`
	const owned = target + ` AND owner = $1::jsonb->>'caller'`
	return map[string]string{
		"create": `INSERT INTO groups (name,owner,members)
 VALUES ($1::jsonb->>'name',$1::jsonb->>'caller',ARRAY(SELECT jsonb_array_elements_text($1::jsonb->'members')))
 RETURNING to_jsonb(groups)`,
		"list": `SELECT to_jsonb(g) FROM groups g WHERE ` + member + `
 AND (NOT ($1::jsonb ? 'after') OR id > ($1::jsonb->>'after')::uuid)
 ORDER BY id LIMIT 16`,
		"get":    `SELECT to_jsonb(g) FROM groups g WHERE ` + target + ` AND ` + member,
		"access": `SELECT to_jsonb(true) FROM groups WHERE ` + target + ` AND ` + member,
		// Row-relative updates serialize concurrent edits without replacing stale rosters.
		"add": `UPDATE groups SET members = CASE
 WHEN ($1::jsonb->>'member') = ANY(members) THEN members
 WHEN cardinality(members) < 256 THEN array_append(members,$1::jsonb->>'member')
 ELSE members END WHERE ` + owned + ` RETURNING to_jsonb(groups)`,
		"remove": `UPDATE groups SET members = array_remove(members,$1::jsonb->>'member')
 WHERE ` + owned + ` AND owner <> $1::jsonb->>'member' RETURNING to_jsonb(groups)`,
		"delete": `DELETE FROM groups WHERE ` + owned + ` RETURNING to_jsonb(groups)`,
	}
}
