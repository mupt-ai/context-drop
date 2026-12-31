package permissions

import _ "embed"

//go:embed migrations/001_policy.sql
var initial string

func Migrations() []string { return []string{initial} }

// Loading also changes the revision so a late write after a timeout cannot
// commit against the snapshot that was just recovered.
func Statements() map[string]string {
	return map[string]string{
		"load": `INSERT INTO policy (directory) VALUES ($1::jsonb)
 ON CONFLICT (singleton) DO UPDATE SET revision = gen_random_uuid()
 RETURNING to_jsonb(policy)`,
		"save": `UPDATE policy SET directory = $1::jsonb->'directory', revision = gen_random_uuid()
 WHERE revision = ($1::jsonb->>'revision')::uuid RETURNING to_jsonb(revision)`,
	}
}
