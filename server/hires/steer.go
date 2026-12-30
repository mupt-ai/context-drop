package hires

import (
	"cmp"
	"context"
	"slices"

	"contextdrop.dev/context-drop/server/corehost"
)

// A message that comes while the hire works on another may join that turn rather than wait for it to
// end: pi-durable steers it into the running work after the current tool round. The server that has the hire offers
// such messages to the worker on the connection the turn runs on (see deliver).
//
// A message joins a turn only when the turn would give it exactly what its own turn would: the same sender in the
// same scope, and no app or sender-paid message on either side. Messages join in the order they came: the first one
// that may not stops the rest behind it, which wait for turns of their own.
//
// Nothing is lost or answered twice when the turn and a steer race. A message offered to a turn is marked with it
// (job.Steer) and stays on the record until the worker's receipt for the turn says the conversation took it; one it
// did not take goes back to waiting when the turn is finished, for a turn of its own. The worker submits a message
// under its ID either way, and pi-durable takes a request ID once.

// Web messages in one conversation each carry a new reply ID. Reports,
// even from the same child, must keep their exact destination.
func sameSource(a, b job) bool {
	return a.Sender == b.Sender && a.Callback == b.Callback &&
		(a.Address == b.Address || a.Callback == "" && (a.Sender == "website" || a.Sender == ""))
}

// A web follow-up may have joined the model's input since the turn began.
// An offer still in flight cannot change the destination of an earlier call.
func (c hire) delegationInput(turn job, seen []string) job {
	if turn.Direct && turn.Sender == "website" && turn.Callback == "" {
		for _, j := range c.Pending {
			if c.steered(j) && j.Scope == turn.Scope && j.Address != "" && slices.Contains(seen, j.ID) {
				turn.Address = j.Address
			}
		}
	}
	return turn
}

// steerable reports whether waiting may join the turn the hire is on, for all that is known of who sent the two.
func steerable(turn, waiting job) bool {
	return turn.Grant == nil && waiting.Grant == nil && turn.App == nil && waiting.App == nil &&
		waiting.OrgKey == turn.OrgKey && waiting.KeyOwner == turn.KeyOwner &&
		waiting.Requester == turn.Requester && waiting.MemberSince == turn.MemberSince &&
		sameSource(turn, waiting) && waiting.Direct == turn.Direct && waiting.Tries == 0 &&
		(turn.OrgKey != "" || turn.Requester != "" || turn.Sender != "")
}

// steered reports whether j was offered to the turn the hire is on now.
func (c hire) steered(j job) bool { return j.Steer != "" && j.Steer == c.Turn }

// taken reports whether the hire has taken in a waiting message: started on it, or offered it to the turn
// it is on.
func (c hire) taken(j job) bool { return j.Tries > 0 || c.steered(j) }

// opensSteering reports whether messages may join turn: the hire is still on it, in the scope it began in.
func (c *hire) opensSteering(turn string) bool {
	t := c.turnJob()
	return t != nil && t.Scope != "" && c.inputScope(*t) == t.Scope && turn == c.Turn &&
		c.ModelFrom != senderPlan && t.Grant == nil && t.App == nil
}

// unseenSteers returns the IDs of steerable messages waiting ahead of any
// non-steerable message for the active turn that the model has not yet seen.
// When seen is nil (a worker that does not report placed offers), only messages
// not yet offered to the worker count as unseen.
func (c hire) unseenSteers(seen []string) []string {
	if !c.opensSteering(c.Turn) {
		return nil
	}
	t, ready := c.turnJob(), c.runnable()
	var out []string
	for _, j := range ready {
		if j.ID == t.ID {
			continue
		}
		if !steerable(*t, j) || c.inputScope(j) != t.Scope || (j.Scope != "" && j.Scope != t.Scope) {
			break
		}
		if seen == nil {
			if j.Steer == "" {
				out = append(out, j.ID)
			}
		} else if !slices.Contains(seen, j.ID) {
			out = append(out, j.ID)
		}
	}
	return out
}

// steer offers the turn the messages that may join it, marking them, and returns up to limit of those the worker
// does not have yet. changed is set when it marked any.
func (c *hire) steer(turn string, have []string, limit int) (out []job, changed bool) {
	if !c.opensSteering(turn) {
		return nil, false
	}
	t, ready := c.turnJob(), c.runnable()
	for i := range c.Pending {
		j := &c.Pending[i]
		// ready is Pending without what waits behind a parked message, in the same order.
		if len(ready) == 0 || j.ID != ready[0].ID {
			continue
		}
		ready = ready[1:]
		if j.ID == t.ID {
			continue
		}
		if !steerable(*t, *j) || c.inputScope(*j) != t.Scope || (j.Scope != "" && j.Scope != t.Scope) {
			break
		}
		if !c.steered(*j) {
			j.Steer, j.Scope, changed = t.ID, t.Scope, true
		}
		if !slices.Contains(have, j.ID) {
			out = append(out, *j)
			if len(out) == limit {
				break
			}
		}
	}
	return out, changed
}

// settle applies how a turn ended to the messages offered to it: those the worker says the conversation took are
// done with along with it, and the rest wait for turns of their own.
func (c *hire) settle(turn string, steered []string) {
	c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.Steer == turn && slices.Contains(steered, p.ID) })
	for i := range c.Pending {
		if c.Pending[i].Steer == turn {
			c.Pending[i].Steer, c.Pending[i].Scope = "", ""
		}
	}
}

// steerOffers marks the messages that may join turn on the hire's record, and returns them as the worker takes them,
// without those it has. It fails with errNoAgent once the turn, its worker, or its requester's membership is over.
func (r *runner) steerOffers(ctx context.Context, ch hire, token, turn string, have []string) ([]inputSpec, error) {
	preview := ch
	preview.Pending = slices.Clone(ch.Pending)
	given, _ := preview.steer(turn, have, maxPending)
	if len(given) == 0 {
		return nil, nil
	}
	fenced := func(mark bool) error {
		return r.updateHosted(ctx, token, false, func(p *hire, held corehost.Held) error {
			t := p.turnJob()
			if !p.opensSteering(turn) || t.Scope != given[0].Scope {
				return errNoAgent
			}
			// All that join share the turn's sender and epoch: this locks that membership until the marks are kept.
			if t.MemberSince != "" {
				if ok, err := held.Current(cmp.Or(t.KeyOwner, t.Requester), t.MemberSince, t.OrgKey); err != nil {
					return err
				} else if !ok {
					return errNoAgent
				}
			}
			if !mark {
				return errNoChange
			}
			marked, changed := p.steer(turn, have, len(given))
			if !slices.EqualFunc(marked, given, func(a, b job) bool { return a.ID == b.ID }) {
				return errNoAgent
			}
			if !changed {
				return errNoChange
			}
			return nil
		})
	}
	// Files are fetched only for a sender who is still a member, and fetching them can take a while, so the
	// membership is checked before it and again after.
	if slices.ContainsFunc(given, func(j job) bool { return len(j.Files) > 0 }) {
		if err := fenced(false); err != nil {
			return nil, err
		}
	}
	out := make([]inputSpec, len(given))
	for i, j := range given {
		out[i] = r.input(ctx, j)
	}
	return out, fenced(true)
}
