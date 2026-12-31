-- psql -XAt -v ON_ERROR_STOP=1 -v org=fixture -f export.sql
SELECT json_build_object(
    'version', 1,
    'org', :'org',
    'domains', json_build_object('people', coalesce(json_agg(json_build_object(
        'org', m.org, 'id', u.id, 'name', u.name, 'email', u.email, 'created_at', u.created_at
    ) ORDER BY u.id), '[]'::json))
)
FROM users u
JOIN org_members m ON m.user_id=u.id
WHERE m.org=:'org';
