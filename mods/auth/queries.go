package auth

import _ "embed"

//go:embed migrations/001_auth.sql
var initial string

func Migrations() []string {
	return []string{initial, "DROP INDEX machine_name", `CREATE TABLE pending_signups (
 person_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 provider text NOT NULL, subject text NOT NULL, email text NOT NULL,
 UNIQUE(provider,subject,email)
)`, `CREATE TABLE invitations (
 email text PRIMARY KEY,
 id uuid NOT NULL DEFAULT gen_random_uuid(),
 expires_at timestamptz NOT NULL
)`, `ALTER TABLE accounts ADD COLUMN last_opened timestamptz`,
		`ALTER TABLE accounts ADD COLUMN console_pins jsonb NOT NULL DEFAULT '[]'`,
		`ALTER TABLE accounts ADD COLUMN agents_layout jsonb, ADD COLUMN agents_layout_revision bigint NOT NULL DEFAULT 0, ADD COLUMN agents_layout_change text`}
}

const inspectSQL = `SELECT to_jsonb(m) FROM metadata m JOIN credentials c USING(id)
 WHERE c.digest=$1::jsonb->>'digest' AND c.revoked_at IS NULL AND c.expires_at > now()`

func Statements() map[string]string {
	return map[string]string{
		"consolePins": `SELECT console_pins FROM accounts WHERE person_id=($1::jsonb->>'person')::uuid`,
		"saveConsolePins": `UPDATE accounts SET console_pins=$1::jsonb->'pins'
 WHERE person_id=($1::jsonb->>'person')::uuid AND console_pins=$1::jsonb->'previous'
 RETURNING console_pins`,
		"agentsLayout": `SELECT jsonb_build_object('layout', agents_layout, 'revision', agents_layout_revision::text)
 FROM accounts WHERE person_id=($1::jsonb->>'person')::uuid`,
		// Accept an exact retry of the last write, including one interrupted by a browser reload.
		"saveAgentsLayout": `UPDATE accounts SET agents_layout=$1::jsonb->'layout', agents_layout_change=$1::jsonb->>'change',
 agents_layout_revision=CASE WHEN agents_layout_change=$1::jsonb->>'change' THEN agents_layout_revision ELSE agents_layout_revision+1 END
 WHERE person_id=($1::jsonb->>'person')::uuid AND (
   (agents_layout_revision=($1::jsonb->>'revision')::bigint AND agents_layout_change IS DISTINCT FROM ($1::jsonb->>'change')) OR
   (agents_layout_revision-1=($1::jsonb->>'revision')::bigint AND agents_layout_change=$1::jsonb->>'change' AND agents_layout=$1::jsonb->'layout')
 ) RETURNING jsonb_build_object('revision', agents_layout_revision::text)`,
		"subject":    `SELECT to_jsonb(google) FROM accounts WHERE person_id=($1::jsonb->>'person')::uuid AND google IS NOT NULL`,
		"visit":      `UPDATE accounts SET last_opened=statement_timestamp() WHERE person_id=($1::jsonb->>'person')::uuid AND google IS NOT NULL RETURNING to_jsonb(google)`,
		"membership": `SELECT to_jsonb(coalesce((extract(epoch FROM last_opened)*1000000)::bigint,0)) FROM accounts WHERE google IS NOT NULL AND encode(sha256(convert_to(($1::jsonb->>'slug') || ':' || google,'UTF8')),'hex')=$1::jsonb->>'key'`,
		"handoff": `WITH cleanup AS (DELETE FROM oauth WHERE expires_at <= now())
 INSERT INTO oauth(proof,next,expires_at) VALUES ($1::jsonb->>'proof',$1::jsonb->>'next',statement_timestamp()+interval '60 seconds')`,
		"begin": `WITH cleanup AS (DELETE FROM oauth WHERE expires_at <= now())
 INSERT INTO oauth(proof,next) VALUES ($1::jsonb->>'proof',$1::jsonb->>'next')`,
		"finish": `DELETE FROM oauth WHERE proof=$1::jsonb->>'proof' AND expires_at > now() RETURNING to_jsonb(next)`,
		// Prefer the immutable provider subject. Only link a second provider
		// when that slot is empty and the verified address matches.
		"lookup": `SELECT jsonb_build_object('person_id', person_id) FROM (
   SELECT person_id, email, CASE $1::jsonb->>'provider' WHEN 'github' THEN github WHEN 'google' THEN google END AS subject
   FROM accounts
 ) a
 WHERE subject=$1::jsonb->>'subject' OR (email=$1::jsonb->>'email' AND subject IS NULL)
 ORDER BY subject IS NULL LIMIT 1`,
		"member":           `SELECT to_jsonb(person_id) FROM accounts WHERE person_id=($1::jsonb->>'person')::uuid`,
		"verified_account": `SELECT to_jsonb(email) FROM accounts WHERE person_id=($1::jsonb->>'person')::uuid AND (github IS NOT NULL OR google IS NOT NULL)`,
		"initialized":      `SELECT to_jsonb(owner) FROM accounts WHERE owner AND $1::jsonb IS NOT NULL`,
		"owner":            `SELECT to_jsonb(owner) FROM accounts WHERE owner AND person_id=($1::jsonb->>'person')::uuid`,
		"lockEmail":        `SELECT 'true'::jsonb FROM pg_advisory_xact_lock(hashtextextended(current_schema() || ':' || ($1::jsonb->>'email'),0))`,
		"invite": `INSERT INTO invitations(email,expires_at)
 SELECT $1::jsonb->>'email',clock_timestamp()+interval '168 hours'
 WHERE NOT EXISTS (SELECT FROM accounts WHERE email=$1::jsonb->>'email')
 ON CONFLICT(email) DO UPDATE SET expires_at=excluded.expires_at,
 id=CASE WHEN invitations.expires_at>clock_timestamp() THEN invitations.id ELSE excluded.id END
 RETURNING to_jsonb(invitations)-'id'`,
		"invitations": `WITH cleanup AS (DELETE FROM invitations WHERE expires_at<=statement_timestamp())
 SELECT to_jsonb(i)-'id' FROM invitations i WHERE expires_at>statement_timestamp() AND $1::jsonb IS NOT NULL ORDER BY email`,
		"cancelInvite": `WITH removed AS (DELETE FROM invitations WHERE email=$1::jsonb->>'email' RETURNING expires_at)
 SELECT to_jsonb(EXISTS(SELECT FROM removed WHERE expires_at>statement_timestamp()))`,
		// Reserve the directory ID before crossing the mod boundary. Only the
		// same verified identity can repeat a partially completed creation.
		"reserve": `WITH invitation AS (
 SELECT id FROM invitations WHERE email=$1::jsonb->>'email' AND expires_at>statement_timestamp()
 ), reserved AS (
 INSERT INTO pending_signups(provider,subject,email)
 SELECT $1::jsonb->>'provider',$1::jsonb->>'subject',$1::jsonb->>'email'
 WHERE NOT ($1::jsonb->>'closed')::bool OR EXISTS (SELECT FROM invitation)
 ON CONFLICT(provider,subject,email) DO UPDATE SET email=excluded.email
 RETURNING person_id)
 SELECT jsonb_build_object('person',person_id,'invitation',(SELECT id FROM invitation)) FROM reserved`,
		// The directory call is outside the transaction. Check the same live
		// invitation again and consume it only with a successful account insert.
		"signup": `WITH locked AS (
 SELECT id,expires_at FROM invitations WHERE email=$1::jsonb->>'email' FOR UPDATE
 ), admitted AS (
 INSERT INTO accounts(person_id,email,github,google,owner)
 SELECT ($1::jsonb->>'person')::uuid,$1::jsonb->>'email',$1::jsonb->>'github',$1::jsonb->>'google',($1::jsonb->>'owner')::bool
 WHERE NOT ($1::jsonb ? 'invitation') OR EXISTS (
 SELECT FROM locked WHERE id=($1::jsonb->>'invitation')::uuid AND expires_at>clock_timestamp())
 RETURNING person_id,email
 ), cleanup AS (DELETE FROM pending_signups WHERE email IN (SELECT email FROM admitted)),
 consumed AS (DELETE FROM invitations WHERE email IN (SELECT email FROM admitted))
 SELECT to_jsonb(person_id) FROM admitted`,
		"link": `WITH linked AS (UPDATE accounts SET email=$1::jsonb->>'email',
 github=coalesce($1::jsonb->>'github',github),google=coalesce($1::jsonb->>'google',google)
 WHERE person_id=($1::jsonb->>'person')::uuid
 AND (github IS NULL OR NOT ($1::jsonb ? 'github') OR github=$1::jsonb->>'github')
 AND (google IS NULL OR NOT ($1::jsonb ? 'google') OR google=$1::jsonb->>'google')
 AND (email=$1::jsonb->>'email' OR github=$1::jsonb->>'github' OR google=$1::jsonb->>'google')
 RETURNING person_id,email), consumed AS (DELETE FROM invitations WHERE email IN (SELECT email FROM linked))
 SELECT to_jsonb(person_id) FROM linked`,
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
