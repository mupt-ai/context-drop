package people

import _ "embed"

//go:embed migrations/001_people.sql
var initial string

//go:embed migrations/002_imported.sql
var imported string

// Migrations is append-only. Storage checks the history on every startup.
func Migrations() []string { return []string{initial, imported} }

// Statements are installed by the distribution. The wire carries only names
// and bound arguments. Only storage selects the organization's schema.
func Statements() map[string]string {
	return map[string]string{
		"imported": `SELECT to_jsonb(p) FROM people p JOIN imported i USING(id,email) WHERE p.email=$1::jsonb->>'email'`,
		"create": `INSERT INTO people (name, email, avatar_url)
			VALUES ($1::jsonb->>'name', $1::jsonb->>'email', $1::jsonb->>'avatar_url')
			RETURNING to_jsonb(people)`,
		"signup": `INSERT INTO people (id,name,email,avatar_url)
 VALUES (($1::jsonb->>'signup_id')::uuid,$1::jsonb->>'name',$1::jsonb->>'email',$1::jsonb->>'avatar_url')
 ON CONFLICT (id) DO UPDATE SET email=excluded.email WHERE people.email=excluded.email
 RETURNING to_jsonb(people)`,
		"get": `SELECT to_jsonb(p) FROM people p WHERE id = ($1::jsonb->>'id')::uuid`,
		"list": `SELECT to_jsonb(p) FROM people p
			WHERE NOT ($1::jsonb ? 'after') OR id > ($1::jsonb->>'after')::uuid
			ORDER BY id LIMIT ($1::jsonb->>'limit')::int`,
		"update": `UPDATE people SET
			name = coalesce($1::jsonb->>'name', name),
			email = nullif(coalesce($1::jsonb->>'email', email), ''),
			avatar_url = nullif(coalesce($1::jsonb->>'avatar_url', avatar_url), ''),
			updated_at = statement_timestamp()
			WHERE id = ($1::jsonb->>'id')::uuid
			RETURNING to_jsonb(people)`,
		"delete": `DELETE FROM people WHERE id = ($1::jsonb->>'id')::uuid RETURNING to_jsonb(people)`,
	}
}
