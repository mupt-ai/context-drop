package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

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
	ErrNotPaid = errors.New("the org has not set up billing for computers: an owner sets it up in the console, " +
		"or gives the agent the org's own E2B key with `cdrop agent edit NAME --e2b-key`")
	ErrUsedUp = errors.New("the org's computer time for this month is used up: an owner can raise its spending limit in the console")
	ErrBusy   = fmt.Errorf("the org has %d computers running, as many as it may at once", MaxComputers)
	ErrNoOrg  = errors.New("the server has no such org")
)

// Computers holds, settles and bills the time persistent agents' computers on the server's E2B account
// run. It is what persistent.Ext's Computers is, on a server that bills orgs for them.
type Computers struct {
	Billing *Client
	Ledger  *managed.Store
	// Created is when an org was made, which billing names it by along with its ID; found is false for
	// an org the server does not have.
	Created func(org string) (created time.Time, found bool, err error)
	Log     *slog.Logger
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

// Run sends settled time to billing every minute, and charges holds whose server went away, until ctx
// ends.
func (c *Computers) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if n, err := c.Ledger.Expire(ctx, time.Now().Add(-stale)); err != nil {
			c.Log.Warn("billing: stale computer holds not charged", "err", err)
		} else if n > 0 {
			c.Log.Warn("billing: charged computer holds whose server went away", "holds", n)
		}
		if err := c.Send(ctx, ""); err != nil && ctx.Err() == nil {
			c.Log.Warn("billing: computer time not sent", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Send sends billing the computer time settled and not yet sent: only org's, when org is given. Time
// billing refuses for good, or of an org that is gone, is set aside and logged.
func (c *Computers) Send(ctx context.Context, org string) error {
	for {
		spent, err := c.Ledger.Unsent(ctx, managed.Sandbox, org, batch)
		if err != nil {
			return err
		}
		for _, sp := range spent {
			if err := c.send(ctx, sp); err != nil {
				return err
			}
		}
		if len(spent) < batch {
			return nil
		}
	}
}

func (c *Computers) send(ctx context.Context, sp managed.Spent) error {
	created, found, err := c.Created(sp.Org)
	if err != nil {
		return err
	}
	if !found {
		c.Log.Error("billing: computer time of an org that is gone was not billed", "org", sp.Org, "hold", sp.ID, "seconds", sp.Cost)
		return c.Ledger.Sent(ctx, sp.Org, sp.ID)
	}
	err = c.Billing.Usage(ctx, sp.Org, created, sp.ID, sp.Cost, sp.At)
	var refused *Refused
	if errors.As(err, &refused) {
		c.Log.Error("billing: billing refused computer time", "org", sp.Org, "hold", sp.ID, "seconds", sp.Cost, "err", err)
	} else if err != nil {
		return err
	}
	return c.Ledger.Sent(ctx, sp.Org, sp.ID)
}

// OrgDeleted sends billing what a deleted org's computers ran that it has not had, then tells it the org
// is gone, so its last invoice has it all. It is called once the org is deleted, with when it was made.
func (c *Computers) OrgDeleted(ctx context.Context, org string, created time.Time) error {
	gone := func(string) (time.Time, bool, error) { return created, true, nil }
	cc := *c
	cc.Created = gone
	if err := cc.Send(ctx, org); err != nil {
		return err
	}
	return c.Billing.OrgDeleted(ctx, org, created)
}
