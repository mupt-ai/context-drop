package organizations

import _ "embed"

//go:embed migrations/001_queue.sql
var initial string

func Migrations() []string { return []string{initial} }

func Statements() map[string]string {
	return map[string]string{
		"create": `SELECT * FROM reserve($1::jsonb)`,
		"ready":  `SELECT to_jsonb(url) FROM reservations WHERE slug=$1::jsonb->>'slug' AND status='ready'`,
		"list": `SELECT jsonb_build_object('slug',slug,'url',url,'status',status)
 FROM reservations WHERE owner_id = $1::jsonb->>'owner' ORDER BY slug`,
		// A crashed last attempt also needs to leave the queue. Return it marked
		// failed so the polling loop can continue without dispatching a sixth time.
		"claim": `WITH candidate AS (
 SELECT id FROM reservations WHERE due <= now()
 ORDER BY due,id LIMIT 1 FOR UPDATE SKIP LOCKED
 )
 UPDATE reservations r SET
 status = CASE WHEN attempt = 5 THEN 'failed' ELSE 'provisioning' END,
 due = CASE WHEN attempt < 5 THEN now() + make_interval(secs => ($1::jsonb->>'lease_seconds')::integer) END,
 owner_email = CASE WHEN attempt < 5 THEN owner_email END,
 attempt = least(attempt+1,5)
 FROM candidate WHERE r.id = candidate.id
 RETURNING jsonb_build_object('id',r.id,'slug',slug,'url',url,'owner_id',owner_id,
 'owner_email',owner_email,'attempt',attempt,'expired',status = 'failed')`,
		// The attempt number fences stale workers, even if they finish after a
		// subsequent worker has claimed the same stable job ID.
		"finish": `WITH result AS (SELECT ($1::jsonb->>'success')::boolean AS ok)
 UPDATE reservations SET
 status = CASE WHEN ok THEN 'ready' WHEN attempt = 5 THEN 'failed' ELSE 'queued' END,
 due = CASE WHEN NOT ok AND attempt < 5 THEN now() + interval '15 seconds' * (1 << (attempt-1)) END,
 owner_email = CASE WHEN NOT ok AND attempt < 5 THEN owner_email END
 FROM result WHERE id = ($1::jsonb->>'id')::uuid AND attempt = ($1::jsonb->>'attempt')::integer
 AND status = 'provisioning' AND due > now()
 RETURNING to_jsonb(status)`,
	}
}
