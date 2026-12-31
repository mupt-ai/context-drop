CREATE TEMP TABLE users(id text,name text,email text,created_at text);
INSERT INTO users VALUES
 ('u_00112233445566778899aabb','Ada','ada@example.org','2025-02-01T02:03:04Z'),
 ('u_0102030405060708090a0b0c','Grace','grace@example.org','2025-03-01T02:03:04Z'),
 ('u_111111111111111111111111','excluded','excluded@example.org','2025-03-01T02:03:04Z');
CREATE TEMP TABLE org_members AS SELECT CASE WHEN name='excluded' THEN 'other' ELSE 'fixture' END AS org,id AS user_id FROM users;
CREATE TEMP TABLE names(org text,member text,name text);
INSERT INTO names VALUES ('fixture','group_00112233445566778899aabb','review'),('fixture','group_111111111111111111111111','excluded');
CREATE TEMP TABLE group_members AS SELECT n.org,n.member AS group_id,m.user_id AS member FROM names n JOIN org_members m USING(org);
INSERT INTO group_members VALUES ('fixture','group_111111111111111111111111','agent-excluded');
CREATE TEMP TABLE extension_state(org text,name text,data text);
INSERT INTO extension_state VALUES ('fixture','agents','{"agents":{"ops":{"name":"ops","names":["deployer","ops"],"session":"pi-1234abcd","model":"demo","prompt":"review","key_sealed":"excluded"},"old":{"name":"excluded"}},"creds":{"excluded":true}}'),
 ('other','agents','{"agents":{"ops":{"name":"excluded","session":"pi-1234abcd"}}}');
CREATE TEMP TABLE extension_log(org text,name text,data text);
INSERT INTO extension_log VALUES ('fixture','agents-log/ops/pi-1234abcd','excluded');
CREATE TEMP TABLE messages AS
 SELECT repeat(i::text,40) AS id,'fixture' AS org,'send' AS kind,true AS human,
 'person' AS sender_kind,'person' AS recipient_kind,
 a.id AS sender,b.id AS recipient,a.id AS reader,b.id AS other_reader,
 '' AS error_code,'' AS error,'' AS answer,1700000000000::bigint AS at,
 CASE WHEN i=1 THEN 1700000000010 ELSE 0 END AS read_at,
 CASE WHEN i<3 THEN 'hello'||i ELSE 'excluded' END AS body
 FROM generate_series(1,5) i,users a,users b WHERE a.name='Ada' AND b.name='Grace';
UPDATE messages SET other_reader='' WHERE id LIKE '3%';
CREATE TEMP TABLE web_messages AS SELECT org,id AS message_id,'null' AS metadata,
 CASE WHEN id LIKE '4%' THEN '[{}]' ELSE '[]' END AS payload FROM messages WHERE id NOT LIKE '5%';
INSERT INTO names SELECT 'fixture',id,'ada-old' FROM users WHERE name='Ada';
ALTER TABLE messages ADD COLUMN reply_to text DEFAULT '', ADD COLUMN thread text DEFAULT 'review';
UPDATE messages SET sender=recipient,recipient=sender,reader=other_reader,other_reader=reader,
 reply_to=repeat('1',40) WHERE id LIKE '2%';
UPDATE web_messages SET metadata='[{"name":"note.txt","size":3,"type":"text/plain"}]',
 payload='[{"name":"note.txt","size":3,"type":"text/plain","data":"YWJj"}]' WHERE message_id LIKE '1%';
