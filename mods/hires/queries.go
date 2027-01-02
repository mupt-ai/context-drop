package hires

import _ "embed"

//go:embed migrations/001_hires.sql
var initial string

//go:embed migrations/002_attempts.sql
var attempts string

//go:embed migrations/003_worker.sql
var workerCredential string

//go:embed migrations/004_tools.sql
var toolsMigration string

func Migrations() []string {
	return []string{initial, attempts, workerCredential, toolsMigration, "ALTER TABLE hires ADD COLUMN subscription jsonb",
		"ALTER TABLE hires ADD COLUMN settings_revision bigint NOT NULL DEFAULT 1",
		"ALTER TABLE hires ADD COLUMN plan_calls integer NOT NULL DEFAULT 0"}
}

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
 SELECT h.id,h.expires_at,h.finished,h.tools,h.tool_epoch,h.delegate_epoch,h.owner,h.delegate FROM hires h
 WHERE ` + worker + ` AND h.lease=($1::jsonb->>'lease')::uuid FOR UPDATE`

// Statements serialize queue and memory mutations on the same hire row.
func Statements() map[string]string {
	return StatementsWithWorkerGuards("true", "true")
}

// StatementsWithWorkerGuards checks credentials for binding and queue leases.
// The separate tool receipt path deliberately retains lockedLease.
func StatementsWithWorkerGuards(bindGuard, leaseGuard string) map[string]string {
	queueLease := `WITH locked AS MATERIALIZED (
 SELECT h.id,h.owner,h.worker_credential,h.expires_at,h.finished FROM hires h
 WHERE ` + worker + ` AND h.lease=($1::jsonb->>'lease')::uuid FOR UPDATE
 ), authorized AS MATERIALIZED (
 SELECT h.id,h.expires_at,h.finished FROM locked h WHERE (` + leaseGuard + `)
 )`
	statements := map[string]string{
		"planPoll": queueLease + ` SELECT to_jsonb(true) FROM authorized WHERE expires_at>clock_timestamp()`,
		"planComplete": queueLease + `
 UPDATE hires h SET plan_calls=h.plan_calls+1 FROM authorized a
 WHERE h.id=a.id AND a.expires_at>clock_timestamp() AND h.plan_calls<5 AND h.model LIKE 'plan:%'
 RETURNING jsonb_build_object('owner',h.owner,'model',h.model)`,
		"bindWorker": `WITH locked AS MATERIALIZED (
 SELECT h.id,h.owner FROM hires h WHERE ` + owned + ` AND h.state='active' FOR UPDATE
 )
 UPDATE hires AS bound SET worker_credential=($1::jsonb->>'credential')::uuid
 FROM locked h WHERE bound.id=h.id AND (` + bindGuard + `) RETURNING to_jsonb(true)`,
		"validWorker": `SELECT to_jsonb(true) FROM hires h WHERE ` + owned + `
 AND state<>'fired' AND worker_credential=($1::jsonb->>'credential')::uuid`,
		"create": `INSERT INTO hires AS h (owner,name,model,instructions)
 VALUES ($1::jsonb->>'actor',$1::jsonb->>'name',$1::jsonb->>'model',$1::jsonb->>'instructions')
 RETURNING ` + profile,
		"list": `SELECT ` + profile + ` FROM hires h WHERE ` + visible + `
 AND (NOT ($1::jsonb ? 'after') OR h.id > ($1::jsonb->>'after')::uuid)
 ORDER BY h.id LIMIT 50`,
		"get": "SELECT " + profile + " FROM hires h WHERE " + target + " AND " + visible,
		"readSettings": `SELECT jsonb_build_object('id',h.id,'revision',h.settings_revision,
 'name',h.name,'model',h.model,'instructions',h.instructions)
 FROM hires h WHERE ` + owned + ` AND h.state <> 'fired'`,
		// The same row serializes claims and edits. Only accept leases already
		// expired at statement start; never reset the retry budget or lease.
		"update": `UPDATE hires h SET name=$1::jsonb->>'name',model=$1::jsonb->>'model',
 instructions=$1::jsonb->>'instructions',settings_revision=settings_revision+1
 WHERE ` + owned + ` AND h.state <> 'fired'
 AND h.settings_revision=($1::jsonb->>'revision')::bigint
 AND (h.lease IS NULL OR h.expires_at <= statement_timestamp()) RETURNING ` + profile,
		"readMemory": "SELECT " + snapshot + " FROM hires h WHERE " + owned,
		"delegate": `UPDATE hires h SET delegate = $1::jsonb->>'principal',
 delegate_epoch=delegate_epoch+CASE WHEN delegate=$1::jsonb->>'principal' THEN 0 ELSE 1 END,
 delegate_memory=CASE WHEN delegate=$1::jsonb->>'principal' THEN delegate_memory ELSE '' END,
 delegate_revision=CASE WHEN delegate=$1::jsonb->>'principal' THEN delegate_revision ELSE 0 END,
 tools=CASE WHEN delegate=$1::jsonb->>'principal' THEN tools ELSE '[]' END,
 tool_epoch=tool_epoch+CASE WHEN delegate=$1::jsonb->>'principal' THEN 0 ELSE 1 END
 WHERE ` + owned + ` AND state <> 'fired' RETURNING ` + profile,
		"pause": `UPDATE hires h SET state='paused', attempts=0, lease=NULL, expires_at=NULL, lease_limit=NULL
 WHERE ` + owned + ` AND state='active' RETURNING ` + profile,
		"resume": `UPDATE hires h SET state='active'
 WHERE ` + owned + ` AND state='paused' RETURNING ` + profile,
		"fire": `UPDATE hires h SET state='fired',subscription=NULL, worker_credential=NULL, delegate='',tools='[]',delegate_memory='', lease=NULL, expires_at=NULL, lease_limit=NULL
 WHERE ` + owned + ` AND state <> 'fired' RETURNING ` + profile,
		"send": `WITH next AS (
 UPDATE hires h SET submitted=submitted+1
 WHERE ` + target + ` AND ` + visible + ` AND state='active'
 RETURNING id,submitted,tool_epoch,delegate_epoch)
 INSERT INTO turns (id,sequence,sender,text,tool_epoch,delegate_epoch)
 SELECT id,submitted,$1::jsonb->>'actor',$1::jsonb->>'text',tool_epoch,delegate_epoch FROM next
 RETURNING to_jsonb(turns)`,
		"history": `SELECT ` + turnView + `
 FROM hires h JOIN turns t USING(id)
 WHERE ` + target + ` AND ` + canReadTurn + ` AND t.sequence > ($1::jsonb->>'after')::bigint
 ORDER BY t.sequence LIMIT 8`,
		// Only one branch can consume the locked head. After three abandoned
		// attempts, fail it atomically and let the next poll claim its successor.
		"claim": `WITH locked AS MATERIALIZED (
 SELECT h.id,h.owner,h.worker_credential,h.finished,h.attempts,h.lease,h.expires_at
 FROM hires h WHERE ` + worker + ` AND h.finished<h.submitted FOR UPDATE
 ), head AS MATERIALIZED (
 SELECT h.id,h.finished,h.attempts FROM locked h
 WHERE (h.lease IS NULL OR h.expires_at <= clock_timestamp()) AND (` + leaseGuard + `)
 ), ready AS (
 SELECT head.*, t AS current_turn, t.sender LIKE 'event:%' OR t.steps<>'[]' OR head.attempts>=3 AS abandoned
 FROM head JOIN turns t ON t.id=head.id AND t.sequence=head.finished+1 FOR UPDATE OF t
 ), exhausted AS (
 UPDATE hires h SET finished=h.finished+1, attempts=0, lease=NULL, expires_at=NULL, lease_limit=NULL
 FROM ready WHERE h.id=ready.id AND ready.abandoned RETURNING h.id,h.finished
 ), failed AS (
 UPDATE turns t SET status='failed' FROM exhausted
 WHERE t.id=exhausted.id AND t.sequence=exhausted.finished
 )
 UPDATE hires h SET plan_calls=0,lease=gen_random_uuid(), expires_at=clock_timestamp()+interval '2 minutes',
 lease_limit=clock_timestamp()+interval '12 minutes', attempts=head.attempts+1
 FROM ready head CROSS JOIN LATERAL (SELECT (head.current_turn).*) t
 WHERE h.id=head.id AND NOT head.abandoned
 RETURNING jsonb_build_object('turn',to_jsonb(t) || '{"status":"running"}'::jsonb,
 'model',h.model,'instructions',h.instructions,'memory',CASE
 WHEN t.sender=h.owner THEN ` + snapshot + `
 WHEN t.sender=h.delegate AND t.sender NOT LIKE 'agent:%' AND t.delegate_epoch=h.delegate_epoch
 THEN jsonb_build_object('text',h.delegate_memory,'revision',h.delegate_revision)
 ELSE '{"text":"","revision":0}'::jsonb END,
 'tools',CASE WHEN h.tool_epoch=t.tool_epoch AND t.sender IN (h.owner,h.delegate)
 THEN (SELECT coalesce(jsonb_agg(g),'[]') FROM jsonb_array_elements(h.tools) g WHERE g->>'sender'=t.sender)
 ELSE '[]'::jsonb END,
 'lease',h.lease,'expires_at',h.expires_at)`,
		"renew": queueLease + `
 UPDATE hires h SET expires_at=least(h.lease_limit,clock_timestamp()+interval '2 minutes')
 FROM authorized a WHERE h.id=a.id AND a.expires_at > clock_timestamp()
 AND h.lease_limit > a.expires_at AND h.lease=($1::jsonb->>'lease')::uuid
 RETURNING jsonb_build_object('expires_at',h.expires_at)`,
		"finish": queueLease + `
 , done AS (
 UPDATE hires h SET finished=h.finished+1, attempts=0, lease=NULL, expires_at=NULL, lease_limit=NULL,
 memory=CASE WHEN t.sender=h.owner THEN coalesce($1::jsonb->>'memory',memory) ELSE memory END,
 revision=revision + CASE WHEN t.sender=h.owner AND $1::jsonb ? 'memory' THEN 1 ELSE 0 END,
 delegate_memory=CASE WHEN t.sender=h.delegate AND t.sender NOT LIKE 'agent:%' AND t.delegate_epoch=h.delegate_epoch
 THEN coalesce($1::jsonb->>'memory',delegate_memory) ELSE delegate_memory END,
 delegate_revision=delegate_revision + CASE WHEN t.sender=h.delegate AND t.sender NOT LIKE 'agent:%' AND t.delegate_epoch=h.delegate_epoch
 AND $1::jsonb ? 'memory' THEN 1 ELSE 0 END
 FROM authorized a JOIN turns t ON t.id=a.id AND t.sequence=a.finished+1 WHERE h.id=a.id AND a.expires_at > clock_timestamp()
 AND h.lease=($1::jsonb->>'lease')::uuid
 RETURNING h.id,h.finished)
 UPDATE turns t SET status=CASE WHEN $1::jsonb ? 'memory' THEN 'completed' ELSE 'failed' END,
 reply=$1::jsonb->>'reply'
 FROM done WHERE t.id=done.id AND t.sequence=done.finished RETURNING to_jsonb(t)`,
	}
	for name, sql := range toolStatements {
		statements[name] = sql
	}
	for name, sql := range subscriptionStatements {
		statements[name] = sql
	}
	return statements
}

const canReadTurn = `(` + actor + `=h.owner OR (` + actor + `=h.delegate AND t.sender=h.delegate AND t.delegate_epoch=h.delegate_epoch))`
const turnView = `(to_jsonb(t)-'steps'-'tool_epoch'-'delegate_epoch'-'steers') || jsonb_build_object('status',CASE
 WHEN t.status <> 'queued' THEN t.status
 WHEN h.state='fired' THEN 'cancelled'
 WHEN t.sequence=h.finished+1 AND h.expires_at > statement_timestamp() THEN 'running'
 ELSE 'queued' END)`
