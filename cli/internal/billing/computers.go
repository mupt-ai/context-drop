package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/managed"
)

const (
	// MessageSeconds is the most computer time one message holds: the server stops a message after 20
	// minutes, and a computer the worker could not pause pauses itself 10 minutes after its last command,
	// which may run 10. A message may still run longer, and is settled at what it ran.
	MessageSeconds = 40 * 60
	// MaxComputers is how many of an org's computers may run at once.
	MaxComputers = 20
	// stale is how long a hold may stay open before it is taken for one whose server went away.
	stale = 2 * time.Hour
	// batch is how many messages' time is sent to billing at a time.
	batch = 200
)

// Why a message's computer is refused, as the agent's model is told.
var (
	ErrNotPaid = errors.New("the org is not on the Team plan, which runs agents' computers on Context Drop's account: " +
		"an owner subscribes on the console's Billing page, or gives the agent the org's own E2B key with `cdrop agent edit NAME --e2b-key`")
	ErrUsedUp = errors.New("the org's computer time for this month is used up: an owner can raise its spending limit in the console")
	ErrBusy   = fmt.Errorf("the org has %d computers running, as many as it may at once", MaxComputers)
	ErrNoOrg  = errors.New("the server has no such org")
)

// Computers holds, settles and bills the time persistent agents' computers on the server's E2B account
// run. It is what persistent.Ext's Computers is, on a server that bills orgs for them. Make one with New.
type Computers struct {
	Billing *Client
	Ledger  *managed.Store
	// Created is when an org was made, which billing names it by along with its ID; found is false for
	// an org the server does not have.
	Created func(org string) (created time.Time, found bool, err error)
	Log     *slog.Logger

	db   *db.DB
	kick chan struct{}
}

// Each hold is kept with when its org was made, so its time is billed to that org even if another is made
// under the name by the time it is sent. A deleted org's computer time not yet sent, and the deleted orgs
// billing has yet to be told of, are kept the same way.
const schema = `
CREATE TABLE IF NOT EXISTS computer_holds (
	org TEXT NOT NULL,
	id TEXT NOT NULL,
	created TEXT NOT NULL,
	at BIGINT NOT NULL,
	PRIMARY KEY (org, id)
);
CREATE TABLE IF NOT EXISTS computer_time_gone (
	org TEXT NOT NULL,
	created TEXT NOT NULL,
	id TEXT NOT NULL,
	seconds BIGINT NOT NULL,
	at BIGINT NOT NULL,
	PRIMARY KEY (org, created, id)
);
CREATE TABLE IF NOT EXISTS computer_orgs_gone (
	org TEXT NOT NULL,
	created TEXT NOT NULL,
	PRIMARY KEY (org, created)
)`

// New is Computers on the server's database d, which keeps the managed ledger.
func New(d *db.DB, billing *Client, created func(org string) (time.Time, bool, error), log *slog.Logger) (*Computers, error) {
	ledger, err := managed.Open(d)
	if err != nil {
		return nil, err
	}
	if err := d.Migrate(schema); err != nil {
		return nil, err
	}
	return &Computers{Billing: billing, Ledger: ledger, Created: created, Log: log, db: d, kick: make(chan struct{}, 1)}, nil
}

// Hold holds a message's computer time, under id, against what org has paid for this month, or says
// why the message may not use its computer.
func (c *Computers) Hold(ctx context.Context, org, id string) error {
	created, found, err := c.Created(org)
	if err != nil {
		return err
	}
	if !found {
		return ErrNoOrg
	}
	e, err := c.Billing.Entitlement(ctx, org, created)
	if err != nil {
		c.Log.Warn("billing: an entitlement was not read", "org", org, "err", err)
		return errors.New("billing could not be reached just now")
	}
	if !e.Active {
		return ErrNotPaid
	}
	// The org's ledger takes its limits from what it paid for, as it is now. A model policy the operator
	// set stays as it is.
	p, _, err := c.Ledger.Policy(ctx, org)
	if err != nil {
		return err
	}
	p.Enabled, p.SandboxSeconds, p.MaxSandboxes = true, min(max(e.SandboxSeconds, 0), managed.MaxSeconds), MaxComputers
	if err := c.Ledger.SetPolicy(ctx, org, p, "billing"); err != nil {
		return err
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO computer_holds VALUES (?, ?, ?, ?) ON CONFLICT (org, id) DO NOTHING`,
		org, id, stamp(created), time.Now().UnixMilli()); err != nil {
		return err
	}
	_, err = c.Ledger.HoldUpTo(ctx, org, managed.Sandbox, id, MessageSeconds)
	switch {
	case errors.Is(err, managed.ErrOverCap):
		return ErrUsedUp
	case errors.Is(err, managed.ErrBusy):
		return ErrBusy
	}
	return err
}

// Settle records the seconds a message's computer ran, which are sent on to billing.
func (c *Computers) Settle(ctx context.Context, org, id string, seconds int64) error {
	return c.Ledger.Settle(ctx, org, managed.Sandbox, id, seconds, "")
}

// Charge counts a message whose computer time is not known, as when its answer was cut off, at all it
// held, against the org's limit. The org is not billed for it.
func (c *Computers) Charge(ctx context.Context, org, id string) error {
	return c.Ledger.Charge(ctx, org, id, "")
}

// OrgDeleting runs in tx, the transaction that deletes org, made at created. The ledger forgets the org,
// so one made later under its name starts with nothing, and its time not yet sent is kept, with the org's
// deletion, for Run to send billing: billing then ends its subscription with a last invoice.
func (c *Computers) OrgDeleting(tx *db.Tx, org string, created time.Time) error {
	unsent, err := managed.ForgetOrg(tx, org, managed.Sandbox)
	if err != nil {
		return err
	}
	at := stamp(created)
	for _, sp := range unsent {
		if _, err := tx.Exec(`INSERT INTO computer_time_gone VALUES (?, ?, ?, ?, ?) ON CONFLICT (org, created, id) DO NOTHING`,
			org, at, sp.ID, sp.Cost, sp.At.UnixMilli()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM computer_holds WHERE org = ?`, org); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO computer_orgs_gone VALUES (?, ?) ON CONFLICT (org, created) DO NOTHING`, org, at)
	return err
}

// Kick has Run send what it has now, rather than at its next minute.
func (c *Computers) Kick() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// Run sends settled time to billing every minute, and when kicked, tells it of deleted orgs, and charges
// holds whose server went away, until ctx ends.
func (c *Computers) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if n, err := c.Ledger.Expire(ctx, time.Now().Add(-stale)); err != nil {
			c.Log.Warn("billing: stale computer holds not charged", "err", err)
		} else if n > 0 {
			c.Log.Warn("billing: charged computer holds whose server went away", "holds", n)
		}
		// A hold kept past any time it could be sent in (charged, or settled at nothing) is let go.
		if _, err := c.db.ExecContext(ctx, `DELETE FROM computer_holds WHERE at < ?`, time.Now().Add(-40*24*time.Hour).UnixMilli()); err != nil {
			c.Log.Warn("billing: old holds not let go", "err", err)
		}
		if err := c.Send(ctx); err != nil && ctx.Err() == nil {
			c.Log.Warn("billing: computer time not sent", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-c.kick:
		}
	}
}

// tries is how many sends in a row may fail before a pass stops: billing is down, not one record bad.
const tries = 3

// Send sends billing the computer time settled and not yet sent, live orgs' and deleted orgs', then tells
// it of the deleted orgs it has had all the time of. Time billing refuses for good is set aside and
// logged. It returns the first error.
func (c *Computers) Send(ctx context.Context) error {
	first := c.sendLive(ctx)
	if err := c.sendGone(ctx); first == nil {
		first = err
	}
	if err := c.tellGone(ctx); first == nil {
		first = err
	}
	return first
}

// failures counts sends that failed in a row, and keeps the first error.
type failures struct {
	n     int
	first error
}

func (f *failures) add(err error) (stop bool) {
	if err == nil {
		f.n = 0
		return false
	}
	if f.first == nil {
		f.first = err
	}
	f.n++
	return f.n >= tries
}

func (c *Computers) sendLive(ctx context.Context) error {
	spent, err := c.Ledger.Unsent(ctx, managed.Sandbox, "", batch)
	if err != nil {
		return err
	}
	var f failures
	for _, sp := range spent {
		created, found, err := c.heldFor(ctx, sp.Org, sp.ID)
		if err == nil && !found {
			continue // deleted since: its time went with its deletion
		}
		if err == nil {
			err = c.deliver(ctx, sp.Org, created, sp)
		}
		if err == nil {
			err = c.Ledger.Sent(ctx, sp.Org, sp.ID)
		}
		if err == nil {
			_, err = c.db.ExecContext(ctx, `DELETE FROM computer_holds WHERE org = ? AND id = ?`, sp.Org, sp.ID)
		}
		if f.add(err) {
			break
		}
	}
	return f.first
}

// heldFor is when the org a hold was made for was made: as the hold kept it, or else the org's now. found
// is false once the org is gone.
func (c *Computers) heldFor(ctx context.Context, org, id string) (time.Time, bool, error) {
	var at string
	err := c.db.QueryRowContext(ctx, `SELECT created FROM computer_holds WHERE org = ? AND id = ?`, org, id).Scan(&at)
	switch {
	case db.NoRows(err):
		return c.Created(org)
	case err != nil:
		return time.Time{}, false, err
	}
	created, err := time.Parse(time.RFC3339Nano, at)
	return created, err == nil, err
}

func (c *Computers) sendGone(ctx context.Context) error {
	rows, err := c.db.QueryContext(ctx, `SELECT org, created, id, seconds, at FROM computer_time_gone ORDER BY at LIMIT ?`, batch)
	if err != nil {
		return err
	}
	type gone struct {
		org, created string
		sp           managed.Spent
	}
	var all []gone
	for rows.Next() {
		var g gone
		var at int64
		if err := rows.Scan(&g.org, &g.created, &g.sp.ID, &g.sp.Cost, &at); err != nil {
			rows.Close()
			return err
		}
		g.sp.Org, g.sp.At = g.org, time.UnixMilli(at).UTC()
		all = append(all, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var f failures
	for _, g := range all {
		created, err := time.Parse(time.RFC3339Nano, g.created)
		if err == nil {
			err = c.deliver(ctx, g.org, created, g.sp)
		}
		if err == nil {
			_, err = c.db.ExecContext(ctx, `DELETE FROM computer_time_gone WHERE org = ? AND created = ? AND id = ?`, g.org, g.created, g.sp.ID)
		}
		if f.add(err) {
			break
		}
	}
	return f.first
}

// tellGone tells billing of each deleted org whose time it has all had.
func (c *Computers) tellGone(ctx context.Context) error {
	rows, err := c.db.QueryContext(ctx, `SELECT g.org, g.created FROM computer_orgs_gone g
		WHERE NOT EXISTS (SELECT 1 FROM computer_time_gone t WHERE t.org = g.org AND t.created = g.created)`)
	if err != nil {
		return err
	}
	type gone struct{ org, created string }
	var all []gone
	for rows.Next() {
		var g gone
		if err := rows.Scan(&g.org, &g.created); err != nil {
			rows.Close()
			return err
		}
		all = append(all, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var f failures
	for _, g := range all {
		created, err := time.Parse(time.RFC3339Nano, g.created)
		if err == nil {
			err = c.Billing.OrgDeleted(ctx, g.org, created)
			var refused *Refused
			if errors.As(err, &refused) {
				c.Log.Error("billing: billing refused an org's deletion", "org", g.org, "err", err)
				err = nil
			}
		}
		if err == nil {
			c.Log.Info("billing: told of a deleted org", "org", g.org)
			_, err = c.db.ExecContext(ctx, `DELETE FROM computer_orgs_gone WHERE org = ? AND created = ?`, g.org, g.created)
		}
		if f.add(err) {
			break
		}
	}
	return f.first
}

// deliver sends one message's time. Time billing refuses for good is logged, and counts as sent.
func (c *Computers) deliver(ctx context.Context, org string, created time.Time, sp managed.Spent) error {
	err := c.Billing.Usage(ctx, org, created, sp.ID, sp.Cost, sp.At)
	var refused *Refused
	if errors.As(err, &refused) {
		c.Log.Error("billing: billing refused computer time", "org", org, "hold", sp.ID, "seconds", sp.Cost, "err", err)
		return nil
	}
	return err
}
