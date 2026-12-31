package auth

import _ "embed"

//go:embed migrations/001_auth.sql
var initial string

func Migrations() []string {
	return []string{initial, "DROP INDEX machine_name", `CREATE TABLE pending_signups (
 person_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 provider text NOT NULL, subject text NOT NULL, email text NOT NULL,
 UNIQUE(provider,subject,email)
)`}
}

const inspectSQL = `SELECT to_jsonb(m) FROM metadata m JOIN credentials c USING(id)
 WHERE c.digest=$1::jsonb->>'digest' AND c.revoked_at IS NULL AND c.expires_at > now()`

func Statements() map[string]string {
	return map[string]string{
		"begin": `WITH cleanup AS (DELETE FROM oauth WHERE expires_at <= now())
 INSERT INTO oauth(proof,next) VALUES ($1::jsonb->>'proof',$1::jsonb->>'next')`,
		"finish": `DELETE FROM oauth WHERE proof=$1::jsonb->>'proof' AND expires_at > now() RETURNING to_jsonb(next)`,
		// Prefer the immutable provider subject. Only link a second provider
		// when that slot is empty and the verified address matches.
		"lookup": `SELECT to_jsonb(a) FROM accounts a
 WHERE to_jsonb(a)->>($1::jsonb->>'provider')=$1::jsonb->>'subject'
 OR (email=$1::jsonb->>'email' AND to_jsonb(a)->>($1::jsonb->>'provider') IS NULL)
 ORDER BY (to_jsonb(a)->>($1::jsonb->>'provider')) IS NULL LIMIT 1`,
		"member":      `SELECT to_jsonb(person_id) FROM accounts WHERE person_id=($1::jsonb->>'person')::uuid`,
		"initialized": `SELECT to_jsonb(owner) FROM accounts WHERE owner AND $1::jsonb IS NOT NULL`,
		// Reserve the directory ID before crossing the mod boundary. Only the
		// same verified identity can repeat a partially completed creation.
		"reserve": `INSERT INTO pending_signups(provider,subject,email)
 VALUES ($1::jsonb->>'provider',$1::jsonb->>'subject',$1::jsonb->>'email')
 ON CONFLICT(provider,subject,email) DO UPDATE SET email=excluded.email
 RETURNING to_jsonb(person_id)`,
		"signup": `WITH cleanup AS (DELETE FROM pending_signups WHERE email=$1::jsonb->>'email')
 INSERT INTO accounts(person_id,email,github,google,owner)
 VALUES (($1::jsonb->>'person')::uuid,$1::jsonb->>'email',$1::jsonb->>'github',$1::jsonb->>'google',($1::jsonb->>'owner')::bool)
 RETURNING to_jsonb(person_id)`,
		"link": `UPDATE accounts SET email=$1::jsonb->>'email',
 github=coalesce($1::jsonb->>'github',github),google=coalesce($1::jsonb->>'google',google)
 WHERE person_id=($1::jsonb->>'person')::uuid
 AND (github IS NULL OR NOT ($1::jsonb ? 'github') OR github=$1::jsonb->>'github')
 AND (google IS NULL OR NOT ($1::jsonb ? 'google') OR google=$1::jsonb->>'google')
 AND (email=$1::jsonb->>'email' OR github=$1::jsonb->>'github' OR google=$1::jsonb->>'google')
 RETURNING to_jsonb(person_id)`,
		"issue": `WITH expired AS (UPDATE credentials SET revoked_at=now()
 WHERE kind='agent' AND label=$1::jsonb->>'label' AND revoked_at IS NULL AND expires_at<=now() RETURNING id)
 INSERT INTO credentials(person_id,kind,label,digest,expires_at)
 SELECT ($1::jsonb->>'person')::uuid,$1::jsonb->>'kind',$1::jsonb->>'label',$1::jsonb->>'digest',
 now()+($1::jsonb->>'ttl')::bigint * interval '1 second' FROM (SELECT count(*) FROM expired) AS completed RETURNING to_jsonb(id)`,
		// Compare after acquiring the row lock, including when a wait
		// crossed expiry. Keep the revocation handle stable across rotations.
		"rotateAgent": `WITH locked AS (
 SELECT id,expires_at FROM credentials WHERE id=($1::jsonb->>'id')::uuid
 AND person_id=($1::jsonb->>'person')::uuid AND kind='agent' AND label=$1::jsonb->>'label'
 AND digest=$1::jsonb->>'current' AND revoked_at IS NULL FOR UPDATE
 )
 UPDATE credentials c SET digest=$1::jsonb->>'next', expires_at=clock_timestamp()+interval '1 hour'
 FROM locked WHERE c.id=locked.id AND locked.expires_at>clock_timestamp() RETURNING to_jsonb(c.id)`,
		// A socket caches its identity. Wait for any unresolved digest
		// replacement and recheck the predicate against the committed row.
		"inspectSocket": inspectSQL + " FOR SHARE OF c",
		"inspect":       inspectSQL,
		"identity": `SELECT to_jsonb(m) FROM metadata m WHERE identity_id=$1::jsonb->>'identity'
 AND kind IN ('machine','agent','key') AND revoked_at IS NULL AND expires_at>now()`,
		"list": `SELECT to_jsonb(m) FROM metadata m WHERE person_id=($1::jsonb->>'person')::uuid
 AND revoked_at IS NULL AND expires_at>now() AND id>coalesce(($1::jsonb->>'after')::uuid,'00000000-0000-0000-0000-000000000000')
 ORDER BY id LIMIT 100`,
		"revoke": `UPDATE credentials SET revoked_at=coalesce(revoked_at,now()) WHERE id=($1::jsonb->>'id')::uuid
 AND (revoked_at IS NULL OR kind='machine') AND (NOT ($1::jsonb ? 'person') OR person_id=($1::jsonb->>'person')::uuid)
 RETURNING (SELECT to_jsonb(m.identity_id) FROM metadata m WHERE m.id=credentials.id)`,
		"start": `WITH cleanup AS (DELETE FROM devices WHERE expires_at<=now())
 INSERT INTO devices(code,poll,machine) VALUES ($1::jsonb->>'code',$1::jsonb->>'poll',$1::jsonb->>'machine')`,
		"approve": `UPDATE devices SET person_id=($1::jsonb->>'person')::uuid,expires_at=now()+interval '10 minutes'
 WHERE code=$1::jsonb->>'code' AND expires_at>now() AND person_id IS NULL RETURNING to_jsonb(machine)`,
		// Delete and mint in one statement so simultaneous polls cannot both win.
		"poll": `WITH claimed AS (
 DELETE FROM devices WHERE poll=$1::jsonb->>'poll' AND expires_at>now() AND person_id IS NOT NULL RETURNING *
 ), minted AS (
 INSERT INTO credentials(person_id,kind,label,digest,expires_at)
 SELECT person_id,'machine',machine,$1::jsonb->>'digest',now()+interval '365 days' FROM claimed
 RETURNING id,label)
 SELECT jsonb_build_object('approved',true,'machine_id',id,'machine',label) FROM minted
 UNION ALL SELECT '{"approved":false}'::jsonb FROM devices
 WHERE poll=$1::jsonb->>'poll' AND expires_at>now() AND person_id IS NULL`,
	}
}
