package hires

// The head row is the serialization point for steering, dispatch, grants,
// pausing and lease changes. Check the actual turn's sender, never model input.
const authorizedStep = lockedLease + `
 ) `
const stepWhere = `t.id=h.id AND t.sequence=h.finished+1
 AND h.expires_at>clock_timestamp() AND h.tool_epoch=t.tool_epoch
 AND (t.sender=h.owner OR (t.sender=h.delegate AND t.delegate_epoch=h.delegate_epoch))
 AND h.tools @> jsonb_build_array(jsonb_build_object(
 'sender',t.sender,'method',$1::jsonb->>'method','target',$1::jsonb->>'target'))`

const priorStep = `t.steps->(($1::jsonb->>'step')::int)`

var toolStatements = map[string]string{
	"tools": "SELECT h.tools FROM hires h WHERE " + owned,
	"setTools": `UPDATE hires h SET tools=$1::jsonb->'tools',tool_epoch=tool_epoch+1
 WHERE ` + owned + ` AND h.state<>'fired' AND NOT EXISTS (
 SELECT FROM jsonb_array_elements($1::jsonb->'tools') g
 WHERE g->>'sender' NOT IN (h.owner,h.delegate)) RETURNING h.tools`,
	"steer": `WITH head AS (
 SELECT h.id,h.finished,h.delegate_epoch,h.owner FROM hires h WHERE ` + target + ` AND ` + visible + `
 AND h.state='active' AND h.finished+1=($1::jsonb->>'sequence')::bigint FOR UPDATE
 ), changed AS (
 UPDATE turns t SET guidance=concat_ws(E'\n',nullif(t.guidance,''),$1::jsonb->>'text'),steers=steers+1
 FROM head h WHERE t.id=h.id AND t.sequence=h.finished+1 AND t.sender=` + actor + `
 AND (t.sender=h.owner OR t.delegate_epoch=h.delegate_epoch)
 AND t.steers<4 AND t.steps='[]' AND t.status='queued' RETURNING t.*
 )
 UPDATE hires h SET lease=NULL,expires_at=NULL,lease_limit=NULL,attempts=0
 FROM changed t WHERE h.id=t.id RETURNING to_jsonb(t)`,
	"activity": `SELECT jsonb_build_object('turn',` + turnView + `,'steps',t.steps)
 FROM hires h JOIN turns t USING(id) WHERE ` + target + ` AND ` + canReadTurn + `
 AND t.sequence=($1::jsonb->>'sequence')::bigint`,
	// Reserve before crossing a mod boundary. A lost receipt stays uncertain
	// and cannot be submitted again, even by a replacement worker.
	"reserveTool": authorizedStep + `UPDATE turns t SET steps=t.steps || jsonb_build_array(
 jsonb_build_object('method',$1::jsonb->>'method','target',$1::jsonb->>'target','status','uncertain'))
 FROM locked h WHERE ` + stepWhere + `
 AND jsonb_array_length(t.steps)=($1::jsonb->>'step')::int
 AND NOT t.steps @> '[{"status":"uncertain"}]' RETURNING to_jsonb(CASE WHEN t.sender=h.owner THEN h.owner ELSE '' END)`,
	"recordTool": authorizedStep + `UPDATE turns t SET steps=jsonb_set(t.steps,ARRAY[$1::jsonb->>'step'],
 ` + priorStep + ` || jsonb_build_object('receipt',$1::jsonb->>'receipt','status',$1::jsonb->>'status'))
 FROM locked h WHERE ` + stepWhere + `
 AND ` + priorStep + `->>'method'=$1::jsonb->>'method' AND ` + priorStep + `->>'target'=$1::jsonb->>'target'
 AND ` + priorStep + `->>'status'=$1::jsonb->>'previous' RETURNING to_jsonb(true)`,
	"pollTool": authorizedStep + `SELECT ` + priorStep + ` FROM turns t,locked h WHERE ` + stepWhere + `
 AND ` + priorStep + `->>'method'=$1::jsonb->>'method' AND ` + priorStep + `->>'target'=$1::jsonb->>'target'
 AND ` + priorStep + `->>'status'='waiting'`,
}
