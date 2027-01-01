package agents

import _ "embed"

//go:embed migrations/001_agents.sql
var initial string

//go:embed migrations/002_managed.sql
var managed string

//go:embed migrations/003_transcripts.sql
var transcripts string

func Migrations() []string { return []string{initial, managed, transcripts} }

const public = "to_jsonb(a) - 'launch' - 'credential_id' - 'output' - 'managed'"
const record = "jsonb_build_object('agent'," + public + ",'credential_id',a.credential_id)"
const target = "a.id=$1::jsonb->>'id'"
const machine = "a.machine_id=$1::jsonb->>'machine_id' AND a.person_id=$1::jsonb->>'person_id'"
const changed = "updated_at=statement_timestamp()"

func Statements() map[string]string {
	return map[string]string{
		"ask_transcript": `SELECT jsonb_build_object('body',t.body,'machine_id',a.machine_id,'person_id',a.person_id)
 FROM agents a JOIN ask_transcripts t ON t.agent_id=a.id
 WHERE ` + target + ` AND NOT a.managed AND t.body IS NOT NULL
 AND (a.person_id=$1::jsonb->>'caller' OR a.machine_id=$1::jsonb->>'caller')`,
		"ask_target": `SELECT to_jsonb(id) FROM agents WHERE starts_with(id,'agent:' || ($1::jsonb->>'target')) OR lower(name)=lower($1::jsonb->>'target') LIMIT 2`,
		"parent": "SELECT to_jsonb(a.machine_id) FROM agents a WHERE " + target +
			" AND a.person_id=$1::jsonb->>'person_id' AND a.credential_id=$1::jsonb->>'credential_id' AND a.state='running'",
		"insert": `INSERT INTO agents AS a (person_id,machine_id,kind,name,launch,state)
 VALUES ($1::jsonb->>'person_id',$1::jsonb->>'machine_id',$1::jsonb#>>'{launch,kind}',
 $1::jsonb#>>'{launch,name}',$1::jsonb->'launch',$1::jsonb->>'state')
 RETURNING ` + record + ` || jsonb_build_object('launch',a.launch)`,
		"get": "SELECT " + public + " FROM agents a WHERE " + target,
		"list": "SELECT " + public + ` FROM agents a
 WHERE (NOT ($1::jsonb ? 'machine_id') OR machine_id=$1::jsonb->>'machine_id')
 AND (NOT ($1::jsonb ? 'after') OR id>$1::jsonb->>'after') ORDER BY id LIMIT 100`,
		"read": "SELECT jsonb_build_object('agent'," + public + ",'output',output) FROM agents a WHERE " + target +
			" AND (person_id=$1::jsonb->>'caller' OR id=$1::jsonb->>'caller' OR machine_id=$1::jsonb->>'caller')",
		"claim": `UPDATE agents a SET managed=true,state='starting',` + changed + `
 WHERE id=(SELECT id FROM agents a WHERE ` + machine + ` AND state='queued'
 ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED)
 RETURNING ` + record + ` || jsonb_build_object('launch',a.launch)`,
		// Keep the credential ID until revocation succeeds. A lost response
		// or failed revoke is recoverable on the next worker inventory.
		"abandoned": `UPDATE agents a SET state=CASE WHEN state='stopping' THEN 'stopped'
 WHEN state IN ('starting','running') THEN 'failed' ELSE state END,launch='{}',` + changed + `
 WHERE id IN (SELECT id FROM agents a WHERE ` + machine + ` AND managed
 AND (state IN ('starting','running','stopping') OR credential_id IS NOT NULL)
 AND NOT (($1::jsonb->'active') ? a.id)
 ORDER BY id LIMIT 16 FOR UPDATE)
 RETURNING ` + record,
		// Move starting rows out of reach of bind. Retain credential IDs
		// until finish has revoked them, including on cleanup retries.
		"revokeMachine": `UPDATE agents a SET state=CASE WHEN state IN ('queued','starting','running','stopping') THEN 'failed' ELSE state END,
 launch='{}',` + changed + `
 WHERE id IN (SELECT id FROM agents WHERE machine_id=$1::jsonb->>'machine_id'
 AND (state IN ('queued','starting','running','stopping') OR credential_id IS NOT NULL)
 ORDER BY id LIMIT 16 FOR UPDATE)
 RETURNING ` + record,
		"released": "UPDATE agents a SET credential_id=NULL WHERE " + target + " AND credential_id=$1::jsonb->>'credential_id' RETURNING " + public,
		"bind": `UPDATE agents a SET credential_id=$1::jsonb->>'credential_id',state='running',launch='{}',` + changed +
			" WHERE " + target + " AND state='starting' RETURNING " + public,
		"fail": "UPDATE agents a SET state='failed',launch='{}'," + changed + " WHERE " + target + " AND state='starting' RETURNING " + public,
		"stop": `UPDATE agents a SET state=CASE WHEN state='running' THEN 'stopping'
 WHEN state IN ('queued','starting') THEN 'stopped' ELSE state END,launch='{}',` + changed +
			" WHERE " + target + " AND (person_id=$1::jsonb->>'caller' OR id=$1::jsonb->>'caller') RETURNING " + record,
		// Only local registrations can supply transcripts, never worker claims
		// (including hires). Serialize replacement and clearing with the report.
		"report": `WITH reported AS (UPDATE agents a SET state=CASE WHEN state='stopping' AND $1::jsonb->>'state'='running'
 THEN 'stopping' ELSE $1::jsonb->>'state' END,output=coalesce($1::jsonb->>'output',''),` + changed +
			" WHERE " + target + " AND " + machine + ` AND (state IN ('running','stopping') OR state=$1::jsonb->>'state')
 AND (NOT managed OR $1::jsonb->>'transcript'='')
 RETURNING a.id,a.managed,` + record + ` AS result),
 saved AS (INSERT INTO ask_transcripts (agent_id,body)
 SELECT id,nullif($1::jsonb->>'transcript','') FROM reported WHERE NOT managed
 ON CONFLICT (agent_id) DO UPDATE SET body=excluded.body
 WHERE ask_transcripts.body IS DISTINCT FROM excluded.body)
 SELECT result FROM reported`,
	}
}
