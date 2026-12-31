package bridge

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"

	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func Migrations() []string {
	return []string{`
 CREATE TABLE installation (singleton boolean PRIMARY KEY CHECK(singleton), sealed text NOT NULL);
 CREATE TABLE oauth_pending (digest text PRIMARY KEY, initiator text NOT NULL, expires timestamptz NOT NULL);
 CREATE TABLE delivery (digest text PRIMARY KEY, received timestamptz NOT NULL DEFAULT now());
 CREATE INDEX delivery_age ON delivery(received);
`, `CREATE TABLE inbox (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, digest text NOT NULL UNIQUE, payload jsonb NOT NULL);`, `ALTER TABLE installation ADD COLUMN generation uuid NOT NULL DEFAULT gen_random_uuid(); CREATE INDEX inbox_target_kind ON inbox ((payload->>'Target'),(payload->>'Kind'),id);`,
		// Old rows have no proof of installation continuity, even if the
		// same account is connected again. Preserve them outside all APIs.
		`ALTER TABLE inbox ADD COLUMN generation uuid;
 CREATE TABLE inbox_archive (id bigint PRIMARY KEY, digest text NOT NULL UNIQUE, payload jsonb NOT NULL);
 WITH unbound AS (DELETE FROM inbox RETURNING id,digest,payload)
 INSERT INTO inbox_archive SELECT * FROM unbound;
 ALTER TABLE inbox ALTER COLUMN generation SET NOT NULL,
 ADD COLUMN singleton boolean NOT NULL DEFAULT true REFERENCES installation(singleton) ON DELETE CASCADE;`}
}

func Statements() map[string]string {
	return map[string]string{
		// Identity allocation is not rolled back. Include uncommitted IDs in
		// the consent boundary; MAX(id) would miss a cancelled, late COMMIT.
		"feed": `SELECT jsonb_build_object('generation',generation,
 'cursor',CASE WHEN NOT ($1::jsonb ? 'generation') THEN coalesce(pg_sequence_last_value('inbox_id_seq'),0)
 ELSE coalesce(e.id,($1::jsonb->>'after')::bigint,0) END,'event',e.payload)
 FROM installation LEFT JOIN LATERAL (
 SELECT id,payload FROM inbox i WHERE i.generation=installation.generation AND $1::jsonb ? 'generation'
 AND id>coalesce(($1::jsonb->>'after')::bigint,0) AND payload->>'Account'=$1::jsonb->>'account'
 AND payload->>'Target'=$1::jsonb->>'target' AND payload->>'Kind'=$1::jsonb->>'kind'
 ORDER BY id LIMIT 1) e ON true WHERE NOT ($1::jsonb ? 'generation') OR generation::text=$1::jsonb->>'generation'`,
		// Serialize identity allocation through commit and reject a webhook
		// verified against an installation that has since been replaced.
		"receive": `WITH current_install AS MATERIALIZED (
 SELECT generation FROM installation WHERE generation=($1::jsonb->>'generation')::uuid FOR UPDATE
 ), added AS (
 INSERT INTO inbox(digest,payload,generation)
 SELECT $1::jsonb->>'digest',$1::jsonb->'payload',generation FROM current_install
 WHERE NOT EXISTS(SELECT FROM inbox_archive WHERE digest=$1::jsonb->>'digest') ON CONFLICT DO NOTHING
 ) SELECT to_jsonb(true) FROM current_install`,
		"event":    `SELECT payload FROM inbox WHERE id=($1::jsonb->>'id')::bigint`,
		"events":   `SELECT jsonb_build_object('id',id,'event',payload) FROM inbox WHERE id>($1::jsonb->>'after')::bigint AND payload->>'Target'=$1::jsonb->>'target' ORDER BY id LIMIT 1`,
		"incoming": `SELECT jsonb_build_object('id',id,'event',payload) FROM inbox WHERE id>($1::jsonb->>'after')::bigint ORDER BY id LIMIT 1`,
		"beginOAuth": `WITH cleanup AS (DELETE FROM oauth_pending WHERE expires <= now())
 INSERT INTO oauth_pending VALUES ($1::jsonb->>'digest',$1::jsonb->>'by',now()+interval '10 minutes')`,
		"consume": `DELETE FROM oauth_pending WHERE digest=$1::jsonb->>'digest' AND expires>now() RETURNING to_jsonb(initiator)`,
		"load":    `SELECT jsonb_build_object('sealed',sealed,'generation',generation) FROM installation WHERE singleton AND $1::jsonb IS NOT NULL`,
		"save": `INSERT INTO installation VALUES(true,$1::jsonb->>'sealed')
 ON CONFLICT(singleton) DO UPDATE SET sealed=excluded.sealed,
 generation=CASE WHEN ($1::jsonb->>'install')::boolean THEN excluded.generation ELSE installation.generation END`,
		"disconnect": `WITH clear AS (DELETE FROM inbox), cancel AS (DELETE FROM oauth_pending) DELETE FROM installation WHERE $1::jsonb IS NOT NULL`,
		"complete": `WITH cleanup AS (DELETE FROM delivery WHERE received < now()-interval '7 days' AND digest<>$1::jsonb->>'digest')
 INSERT INTO delivery(digest) VALUES($1::jsonb->>'digest') ON CONFLICT DO NOTHING`,
		"delivered": `SELECT to_jsonb(true) FROM delivery WHERE digest=$1::jsonb->>'digest'`,
	}
}

type Grant struct {
	generation                     string
	Account, By, Bot, Installation string
	Token
}

func (b *Bridge) vault(ctx modkit.Context) (cipher.AEAD, []byte, error) {
	block, err := aes.NewCipher(b.Config.Key)
	if err != nil {
		return nil, nil, err
	}
	a, err := cipher.NewGCMWithRandomNonce(block)
	return a, []byte(ctx.Self().Namespace + "/" + ctx.Self().ID), err
}

func (b *Bridge) save(ctx modkit.Context, g Grant, install bool) error {
	a, scope, err := b.vault(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = storage.Query[bool](ctx, "save", map[string]any{"sealed": a.Seal(nil, nil, raw, scope), "install": install})
	return err
}

func (b *Bridge) load(ctx modkit.Context) (Grant, error) {
	rows, err := storage.Query[struct {
		Sealed     []byte
		Generation string
	}](ctx, "load", struct{}{})
	if err != nil || len(rows) == 0 {
		return Grant{}, err
	}
	a, scope, err := b.vault(ctx)
	if err != nil {
		return Grant{}, err
	}
	raw, err := a.Open(nil, nil, rows[0].Sealed, scope)
	var g Grant
	if err != nil || json.Unmarshal(raw, &g) != nil {
		return Grant{}, errors.New("cannot open installation")
	}
	g.generation = rows[0].Generation
	return g, nil
}
