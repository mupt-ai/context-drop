package cloudvm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"

	"contextdrop.dev/context-drop/services/server/db"
)

// The org database coordinates replicas. The sandbox binding is independent of
// lease revisions so a concurrent tombstone cannot lose a newly created ID.
type e2b struct {
	db                    *db.DB
	key, template, script string
}

func FromEnv(d *db.DB) (*Manager, error) {
	template := strings.TrimSpace(os.Getenv("CDROP_CLOUD_E2B_TEMPLATE"))
	if template == "" {
		return nil, nil
	}
	key := strings.TrimSpace(os.Getenv("CONTEXT_DROP_E2B_KEY"))
	if key == "" {
		key = strings.TrimSpace(os.Getenv("E2B_API_KEY"))
	}
	if key == "" {
		return nil, errors.New("missing E2B key")
	}
	script := os.Getenv("CDROP_CLOUD_E2B_SCRIPT")
	if script == "" {
		script = "/opt/cloud-pi/provider.mjs"
	}
	if _, err := os.Stat(script); err != nil {
		return nil, err
	}
	if _, err := exec.LookPath("node"); err != nil {
		return nil, err
	}
	return New(&e2b{d, key, template, script}), nil
}

func (p *e2b) Load(ctx context.Context, id string) (s State, rev string, err error) {
	var raw string
	err = p.db.QueryRowContext(ctx, "SELECT state, revision FROM cloud_e2b WHERE machine=?", id).Scan(&raw, &rev)
	if db.NoRows(err) {
		return State{}, "", nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &s)
	}
	return
}

func (p *e2b) Save(ctx context.Context, id string, s State, rev string) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	q := "UPDATE cloud_e2b SET state=?,revision=? WHERE machine=? AND revision=?"
	args := []any{string(raw), rand.Text(), id}
	if rev == "" {
		q = "INSERT INTO cloud_e2b(state,revision,machine) VALUES(?,?,?) ON CONFLICT(machine) DO NOTHING"
	} else {
		args = append(args, rev)
	}
	r, err := p.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

func (p *e2b) List(ctx context.Context) (map[string]State, error) {
	rows, err := p.db.QueryContext(ctx, "SELECT machine,state FROM cloud_e2b")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]State{}
	for rows.Next() {
		var id, raw string
		var s State
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return nil, err
		}
		out[id] = s
	}
	return out, rows.Err()
}

type sandbox struct {
	provider *e2b
	machine  string
	ID       string
	Resumed  bool
	Output   string
	Asleep   bool
}

func (b *sandbox) Fresh() bool { return b.Resumed }

// Only the SDK process receives the provider key. Never include subprocess
// output in an error: it may contain grants or guest-controlled text.
func (b *sandbox) call(ctx context.Context, action string, input []byte) error {
	p := b.provider
	data, err := json.Marshal(map[string]string{"action": action, "machine": b.machine, "id": b.ID, "template": p.template, "key": p.key, "input": string(input)})
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "node", p.script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	if err != nil || json.Unmarshal(out, b) != nil {
		return errors.New("E2B " + action + " failed")
	}
	if b.Asleep {
		return ErrAsleep
	}
	return nil
}

func (b *sandbox) Exec(ctx context.Context, argv []string, input []byte) ([]byte, error) {
	action := "bootstrap"
	switch strings.Join(argv, " ") {
	case "/usr/local/bin/cdrop-guest":
	case "/usr/sbin/runuser -u pi -- /usr/local/bin/cdrop-inspect":
		action = "inspect"
	default:
		return nil, errors.New("unknown guest command")
	}
	err := b.call(ctx, action, input)
	return []byte(b.Output), err
}

func (p *e2b) box(ctx context.Context, id string) (*sandbox, error) {
	b := &sandbox{provider: p, machine: id}
	err := p.db.QueryRowContext(ctx, "SELECT sandbox FROM cloud_e2b WHERE machine=?", id).Scan(&b.ID)
	return b, err
}

func (p *e2b) Wake(ctx context.Context, id string) (VM, error) {
	b, err := p.box(ctx, id)
	if err != nil {
		return nil, err
	}
	old := b.ID
	if err = b.call(ctx, "wake", nil); err != nil {
		return nil, err
	}
	if b.ID == "" || old != "" && old != b.ID {
		return nil, ErrConflict
	}
	if old == "" {
		r, err := p.db.ExecContext(ctx, "UPDATE cloud_e2b SET sandbox=? WHERE machine=? AND sandbox=''", b.ID, id)
		if err != nil {
			return nil, err
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			return nil, ErrConflict
		}
	}
	return b, nil
}

func (p *e2b) Running(ctx context.Context, id string) (VM, error) {
	b, err := p.box(ctx, id)
	if err != nil {
		return nil, err
	}
	if b.ID == "" {
		return nil, ErrAsleep
	}
	return b, nil
}

func (p *e2b) Snapshot(ctx context.Context, id string) error {
	b, err := p.box(ctx, id)
	if err != nil {
		return err
	}
	return b.call(ctx, "pause", nil)
}

func (p *e2b) Delete(ctx context.Context, id string) error {
	b, err := p.box(ctx, id)
	if err != nil {
		return err
	}
	return b.call(ctx, "delete", nil)
}
