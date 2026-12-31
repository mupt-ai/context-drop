package hires

import _ "embed"

//go:embed migrations/001_hires.sql
var initial string

//go:embed migrations/002_attempts.sql
var attempts string

//go:embed migrations/003_worker.sql
var workerCredential string

func Migrations() []string { return []string{initial, attempts, workerCredential} }

const (
	actor   = "($1::jsonb->>'actor')"
	target  = "h.id = ($1::jsonb->>'id')::uuid"
	owned   = target + " AND h.owner = " + actor
	visible = actor + " IN (h.owner, h.delegate)"
	worker  = target + " AND h.state = 'active' AND " + actor + " = 'agent:' || h.id::text"
	// Explicit projection keeps the lease, instructions and memory private.
	profile = `jsonb_build_object('id',h.id,'agent','agent:' || h.id::text,
 'owner',h.owner,'delegate',h.delegate,'name',h.name,'model',h.model,
 'state',h.state,'submitted',h.submitted,'finished',h.finished)`
	snapshot = `jsonb_build_object('text',h.memory,'revision',h.revision)`
)

// Check expiry only after taking the row lock. Waiting can outlive the lease.
const lockedLease = `WITH locked AS (
 SELECT h.id,h.expires_at FROM hires h
 WHERE ` + worker + ` AND h.lease=($1::jsonb->>'lease')::uuid FOR UPDATE`

// Statements serialize queue and memory mutations on the same hire row.
func Statements() map[string]string {
	return map[string]string{
		"bindWorker": `UPDATE hires AS h SET worker_credential=($1::jsonb->>'credential')::uuid
 WHERE ` + owned + ` AND state='active' RETURNING to_jsonb(true)`,
		"validWorker": `SELECT to_jsonb(true) FROM hires h WHERE ` + owned + `
 AND state<>'fired' AND worker_credential=($1::jsonb->>'credential')::uuid`,
		"create": `INSERT INTO hires AS h (owner,name,model,instructions)
 VALUES ($1::jsonb->>'actor',$1::jsonb->>'name',$1::jsonb->>'model',$1::jsonb->>'instructions')
 RETURNING ` + profile,
		"list": `SELECT ` + profile + ` FROM hires h WHERE ` + visible + `
 AND (NOT ($1::jsonb ? 'after') OR h.id > ($1::jsonb->>'after')::uuid)
 ORDER BY h.id LIMIT 50`,
		"get":        "SELECT " + profile + " FROM hires h WHERE " + target + " AND " + visible,
		"readMemory": "SELECT " + snapshot + " FROM hires h WHERE " + owned,
		"delegate": `UPDATE hires h SET delegate = $1::jsonb->>'principal'
 WHERE ` + owned + ` AND state <> 'fired' RETURNING ` + profile,
		"pause": `UPDATE hires h SET state='paused', attempts=0, lease=NULL, expires_at=NULL, lease_limit=NULL
 WHERE ` + owned + ` AND state='active' RETURNING ` + profile,
		"resume": `UPDATE hires h SET state='active'
 WHERE ` + owned + ` AND state='paused' RETURNING ` + profile,
		"fire": `UPDATE hires h SET state='fired', worker_credential=NULL, delegate='', lease=NULL, expires_at=NULL, lease_limit=NULL
 WHERE ` + owned + ` AND state <> 'fired' RETURNING ` + profile,
		"send": `WITH next AS (
 UPDATE hires h SET submitted=submitted+1
 WHERE ` + target + ` AND ` + visible + ` AND state='active'
 RETURNING id,submitted)
 INSERT INTO turns (id,sequence,sender,text)
 SELECT id,submitted,$1::jsonb->>'actor',$1::jsonb->>'text' FROM next
 RETURNING to_jsonb(turns)`,
		"history": `SELECT to_jsonb(t) || jsonb_build_object('status',CASE
 WHEN t.status <> 'queued' THEN t.status
 WHEN h.state='fired' THEN 'cancelled'
 WHEN t.sequence=h.finished+1 AND h.expires_at > statement_timestamp() THEN 'running'
 ELSE 'queued' END)
 FROM hires h JOIN turns t USING(id)
 WHERE ` + target + ` AND ` + visible + ` AND t.sequence > ($1::jsonb->>'after')::bigint
 ORDER BY t.sequence LIMIT 8`,
		// Only one branch can consume the locked head. After three abandoned
		// attempts, fail it atomically and let the next poll claim its successor.
		"claim": `WITH head AS (
 SELECT h.id,h.finished,h.attempts FROM hires h WHERE ` + worker + `
 AND h.finished<h.submitted AND (h.lease IS NULL OR h.expires_at <= clock_timestamp())
 FOR UPDATE
 ), exhausted AS (
 UPDATE hires h SET finished=h.finished+1, attempts=0, lease=NULL, expires_at=NULL, lease_limit=NULL
 FROM head WHERE h.id=head.id AND head.attempts>=3 RETURNING h.id,h.finished
 ), failed AS (
 UPDATE turns t SET status='failed' FROM exhausted
 WHERE t.id=exhausted.id AND t.sequence=exhausted.finished
 )
 UPDATE hires h SET lease=gen_random_uuid(), expires_at=clock_timestamp()+interval '2 minutes',
 lease_limit=clock_timestamp()+interval '12 minutes', attempts=head.attempts+1
 FROM head JOIN turns t ON t.id=head.id AND t.sequence=head.finished+1
 WHERE h.id=head.id AND head.attempts<3
 RETURNING jsonb_build_object('turn',to_jsonb(t) || '{"status":"running"}'::jsonb,
 'model',h.model,'instructions',h.instructions,'memory',` + snapshot + `,
 'lease',h.lease,'expires_at',h.expires_at)`,
		"renew": lockedLease + `
 )
 UPDATE hires h SET expires_at=least(h.lease_limit,clock_timestamp()+interval '2 minutes')
 FROM locked WHERE h.id=locked.id AND locked.expires_at > clock_timestamp()
 AND h.lease_limit > locked.expires_at AND h.lease=($1::jsonb->>'lease')::uuid
 RETURNING jsonb_build_object('expires_at',h.expires_at)`,
		"finish": lockedLease + `
 ), done AS (
 UPDATE hires h SET finished=finished+1, attempts=0, lease=NULL, expires_at=NULL, lease_limit=NULL,
 memory=coalesce($1::jsonb->>'memory',memory),
 revision=revision + CASE WHEN $1::jsonb ? 'memory' THEN 1 ELSE 0 END
 FROM locked WHERE h.id=locked.id AND locked.expires_at > clock_timestamp()
 AND h.lease=($1::jsonb->>'lease')::uuid
 RETURNING h.id,h.finished)
 UPDATE turns t SET status=CASE WHEN $1::jsonb ? 'memory' THEN 'completed' ELSE 'failed' END,
 reply=$1::jsonb->>'reply'
 FROM done WHERE t.id=done.id AND t.sequence=done.finished RETURNING to_jsonb(t)`,
	}
}
