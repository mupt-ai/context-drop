-- One statement, one snapshot. Project only allowlisted fields.
WITH members AS (
    SELECT m.org, u.id, u.name, u.email, u.created_at,n.name AS alias
    FROM users u JOIN org_members m ON m.user_id=u.id
    LEFT JOIN names n ON n.org=m.org AND n.member=u.id
    WHERE m.org=:'org'
), rosters AS (
    SELECT n.org, n.member AS id, n.name, '' AS owner,
           array_agg(g.member ORDER BY g.member) AS members,
           count(g.member)>0 AND count(g.member)=count(p.id) AS eligible
    FROM names n
    LEFT JOIN group_members g ON g.org=n.org AND g.group_id=n.member
    LEFT JOIN members p ON p.id=g.member
    WHERE n.org=:'org' AND left(n.member,6)='group_'
    GROUP BY n.org,n.member,n.name
), workers AS (
    SELECT e.org, h->>'name' AS source_name, CASE WHEN coalesce(h->>'session','')='' AND h->>'name'=k AND k<>''
            THEN 'pi-' || left(encode(sha256(convert_to('pi:agents/' || e.org || '/' || k, 'UTF8')), 'hex'),8)
            ELSE h->>'session' END AS session, coalesce(h->'names'->>0,h->>'name') AS name,
           CASE WHEN jsonb_typeof(h->'names')='array' THEN (h->'names')-0 ELSE '[]'::jsonb END AS aliases,
           '' AS owner, coalesce(h->>'model','') AS model,
           coalesce(h->>'prompt','') AS instructions, '' AS memory
    FROM extension_state e
    CROSS JOIN LATERAL jsonb_each(nullif(e.data::jsonb->'agents','null'::jsonb)) AS a(k,h)
    WHERE e.org=:'org' AND e.name='agents'
), dms AS (
    SELECT m.org,m.id,m.sender,m.recipient,m.body,m.at,m.read_at,m.reply_to,m.thread,
           (SELECT jsonb_agg(jsonb_build_object('name',f->>'name','size',f->'size','data',f->>'data') ORDER BY pos)
            FROM jsonb_array_elements(nullif(w.payload::jsonb,'null')) WITH ORDINALITY AS a(f,pos)) AS files
    FROM messages m JOIN web_messages w ON w.org=m.org AND w.message_id=m.id
    JOIN members s ON s.id=m.sender JOIN members r ON r.id=m.recipient
    WHERE m.org=:'org' AND m.kind='send' AND m.human
      AND m.sender_kind='person' AND m.recipient_kind='person'
      AND m.reader=m.sender AND m.other_reader=m.recipient
      AND m.error_code='' AND m.error='' AND m.answer=''
      AND coalesce(nullif(w.metadata::jsonb,'null'),'[]') =
          coalesce((SELECT jsonb_agg(f-'data'::text ORDER BY pos)
                    FROM jsonb_array_elements(nullif(w.payload::jsonb,'null')) WITH ORDINALITY AS a(f,pos)), '[]')
      AND NOT EXISTS (SELECT FROM jsonb_array_elements(nullif(w.payload::jsonb,'null')) f
                      WHERE NOT (f ?& ARRAY['name','size','data'])
                         OR (f->>'size')::int NOT BETWEEN 1 AND 524288)
)
SELECT json_build_object(
    'version',2,'org',:'org',
    'domains',json_build_object(
        'people',coalesce((SELECT json_agg(p ORDER BY id) FROM members p),'[]'),
        'groups',coalesce((SELECT json_agg(to_jsonb(g)-'eligible' ORDER BY id) FROM rosters g WHERE eligible),'[]'),
        'hires',coalesce((SELECT json_agg(h ORDER BY session) FROM workers h WHERE session ~ '^pi-[a-f0-9]{8}$'),'[]'),
        'messages',coalesce((SELECT json_agg(d ORDER BY at,id) FROM dms d),'[]')
    ),
    'excluded',json_build_object(
        'groups',(SELECT count(*) FROM rosters WHERE NOT eligible),
        'hires',(SELECT count(*) FROM workers WHERE session IS NULL OR session !~ '^pi-[a-f0-9]{8}$'),
        'hire_log_entries',(SELECT count(*) FROM extension_log WHERE org=:'org' AND name LIKE 'agents-log/%'),
        'messages',(SELECT count(*) FROM messages WHERE org=:'org')-(SELECT count(*) FROM dms)
    )
);
