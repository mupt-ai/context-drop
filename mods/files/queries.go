package files

import _ "embed"

//go:embed migrations/001_files.sql
var initial string

func Migrations() []string { return []string{initial} }

func Statements() map[string]string {
	const metadata = `jsonb_build_object('id',id,'name',name,'owner',owner,'to',recipient,
    'size',octet_length(content),'sha256',sha256,'created_at',created_at)`
	const target = `id = ($1::jsonb->>'id')::uuid`
	const owned = `owner = $1::jsonb->>'caller'`
	const readable = target + ` AND (` + owned + ` OR ($1::jsonb->>'caller') = ANY(readers))`
	return map[string]string{
		"upload": `INSERT INTO attachments (name,owner,recipient,readers,content,sha256)
    VALUES ($1::jsonb->>'name',$1::jsonb->>'caller',$1::jsonb->>'to',
    ARRAY(SELECT jsonb_array_elements_text($1::jsonb->'readers')),
    decode($1::jsonb->>'data','base64'),$1::jsonb->>'sha256')
    RETURNING ` + metadata,
		"get": `SELECT ` + metadata + ` FROM attachments WHERE ` + readable,
		"download": `SELECT jsonb_build_object('file',` + metadata + `,
    'data',replace(encode(content,'base64'),chr(10),'')) FROM attachments WHERE ` + readable,
		"delete": `DELETE FROM attachments WHERE ` + target + ` AND ` + owned + ` RETURNING ` + metadata,
	}
}
