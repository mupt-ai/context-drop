package hires

import (
	"context"
	"slices"
)

// Reports can't steer a website turn. The next report already queued in
// this conversation can finish its unanswered inputs, but doesn't inherit
// website authority. Never carry them past another input or a later receipt.
func (c *hire) carryWebReplies(turn job, accepted []string) {
	if turn.Sender != "website" || !turn.Direct || turn.Scope == "" || turn.Scope != c.inputScope(turn) {
		return
	}
	var replies []string
	for i := range c.Pending {
		j := &c.Pending[i]
		if j.ID == turn.ID || c.steered(*j) && slices.Contains(accepted, j.ID) {
			if j.Human && j.Direct && j.Sender == "website" &&
				j.WebMessage != "" && j.Address == "web:"+j.WebMessage && !j.WebAttempted && j.Scope == turn.Scope &&
				j.Grant == nil && j.OrgKey == "" && j.App == nil {
				replies = append(replies, j.Address)
			}
			continue
		}
		if c.inputScope(*j) != turn.Scope {
			continue
		}
		if j.InterruptedTurn == turn.ID && j.Callback != "" && j.Direct && j.CallbackScope == turn.Scope && j.Tries == 0 && !j.Parked {
			j.InterruptedWeb = replies
		}
		return
	}
}

// Reserve before dispatch so concurrent calls and worker retries can't
// spend a carried reply twice, even if delivery has an ambiguous outcome.
// The original website turn can still retry its own send.
func (e *Ext) reserveWebReply(ctx context.Context, org, auth string, ch hire, to string) error {
	turn := ch.turnJob()
	if turn.Callback != "" && turn.Address == to {
		return nil
	}
	return e.updateInbox(ctx, org, ch.Name, func(c *hire) error {
		j := c.turnJob()
		if j == nil || j.ID != turn.ID || j.Scope != turn.Scope || !c.hosts(auth) || !c.turnScopeValid(*j) || !c.allowsWebAddress(to) {
			return errNoAgent
		}
		if j.Callback != "" {
			j.InterruptedWeb = slices.DeleteFunc(j.InterruptedWeb, func(address string) bool { return address == to })
			return nil
		}
		for i := range c.Pending {
			p := &c.Pending[i]
			if (p.ID == j.ID || c.steered(*p)) && p.Address == to && !p.WebAttempted {
				p.WebAttempted = true
				return nil
			}
		}
		return errNoChange
	})
}
