package hires

import (
	"cmp"
	"context"
	"slices"
	"time"

	"contextdrop.dev/context-drop/services/server/corehost"
)

// A message that comes while the hire works on another joins that turn rather than wait for it to end: pi-durable
// steers it into the running work after the current tool round. The server that has the hire offers such messages to the
// worker on the connection the turn runs on (see deliver).
//
// Every message of the turn's own log may join it, whoever sent it and from wherever: the org's all go to one (see
// scope.go). The others wait for turns of their own, as does an app's or a sender-paid one. Messages join in the order
// they came.
//
// Nothing is lost or answered twice when the turn and a steer race. A message offered to a turn is marked with it
// (job.Steer) and stays on the record until the worker's receipt for the turn says the conversation took it; one it
// did not take goes back to waiting when the turn is finished, for a turn of its own. The worker submits a message
// under its ID either way, and pi-durable takes a request ID once.

// joins reports whether the waiting message w may join turn t.
func (c hire) joins(t, w job) bool {
	return w.ID != t.ID && w.Tries == 0 && w.Grant == nil && w.App == nil &&
		c.inputScope(w) == t.Scope && (w.Scope == "" || w.Scope == t.Scope)
}

// takesIn reports whether turn t still takes in w. A turn that everyone's messages kept joining would run into the time
// limit, so after a while it takes only those of the chats it is already on: more of what it works on, or word to stop.
func (c hire) takesIn(t, w job) bool {
	return c.steered(w) || t.OpenUntil.IsZero() || time.Now().Before(t.OpenUntil) || c.inChat(t, w, nil)
}

// fits reports whether the files of w may join the turn too. The worker writes what joins in one round to the log at once,
// and an entry of it takes no more than one message's worth (see maxLogEntry). One that does not fit waits for its own turn.
func (c hire) fits(w job) bool {
	size := func(j job) (n int64) {
		for _, f := range j.Files {
			n += cmp.Or(f.Size, maxAttachmentBytes)
		}
		return min(n, maxAttachedBytes)
	}
	total := size(w)
	if c.steered(w) || total == 0 {
		return true
	}
	for _, j := range c.Pending {
		if c.steered(j) {
			total += size(j)
		}
	}
	return total <= maxAttachedBytes
}

// sameChat reports whether two messages are from one conversation with the hire: the same person in the same place, or
// the same agent.
func sameChat(a, b job) bool {
	if a.Requester != b.Requester || a.MemberSince != b.MemberSince || a.ReplyAgent != b.ReplyAgent {
		return false
	}
	return a.ReplyAgent != "" || a.Sender == b.Sender && (a.Requester != "" || a.Sender != "")
}

// steered reports whether j was offered to the turn the hire is on now.
func (c hire) steered(j job) bool { return j.Steer != "" && j.Steer == c.Turn }

// taken reports whether the hire has taken in a waiting message: started on it, or offered it to the turn
// it is on.
func (c hire) taken(j job) bool { return j.Tries > 0 || c.steered(j) }

// inTurn returns the messages of turn t the model has: its own, and those that joined it and are in seen, or all that
// were offered when seen is nil (a worker that does not report placed offers).
func (c hire) inTurn(t job, seen []string) []job {
	out := []job{t}
	for _, j := range c.Pending {
		if j.ID != t.ID && c.steered(j) && (seen == nil || slices.Contains(seen, j.ID)) {
			out = append(out, j)
		}
	}
	return out
}

// senders returns one message of each sender of turn t, its own first. The turn works for them all, and nothing tells
// what it does for one from the rest, so it stops when any of them may no longer have it done.
func (c hire) senders(t job) []job {
	var out []job
	for _, j := range c.inTurn(t, nil) {
		if !slices.ContainsFunc(out, func(o job) bool {
			return o.Requester == j.Requester && o.MemberSince == j.MemberSince && o.OrgKey == j.OrgKey
		}) {
			out = append(out, j)
		}
	}
	return out
}

// inChat reports whether w is from a chat the turn already has a message of.
func (c hire) inChat(t, w job, seen []string) bool {
	return slices.ContainsFunc(c.inTurn(t, seen), func(j job) bool { return sameChat(j, w) })
}

// opensSteering reports whether messages may join turn: the hire is still on it, set up as it was when it began.
func (c *hire) opensSteering(turn string) bool {
	t := c.turnJob()
	return t != nil && turn == c.Turn && c.unchanged(*t) && c.ModelFrom != senderPlan && t.Grant == nil && t.App == nil
}

// unseenSteers returns the IDs of the messages the model has not seen that come from a chat it is answering in the
// active turn: what it sends now could be out of date there. Those from elsewhere wait for the next boundary.
// When seen is nil (a worker that does not report placed offers), only messages not yet offered to the worker count.
func (c hire) unseenSteers(seen []string) []string {
	if !c.opensSteering(c.Turn) {
		return nil
	}
	t := c.turnJob()
	var out []string
	for _, j := range c.Pending {
		if c.joins(*t, j) && c.fits(j) && (seen == nil && j.Steer == "" || seen != nil && !slices.Contains(seen, j.ID)) && c.inChat(*t, j, seen) {
			out = append(out, j.ID)
		}
	}
	return out
}

// askedFrom is the chat what the model does now is for: the one place all it has in the turn came from, or empty when that
// is several. A website message has an address of its own, so there the latest of the same person stands for the chat.
func (c hire) askedFrom(t job, seen []string) chat {
	at, last := t.chat(), t
	for _, j := range c.inTurn(t, seen)[1:] {
		switch asked := j.chat(); {
		case asked.same(at):
			if asked.asker != at.asker {
				at.asker = asker{} // several people in one place
			}
		case j.Sender == "website" && sameChat(j, last):
			at, last = asked, j
		default:
			return chat{}
		}
	}
	return at
}

// steer offers the turn the messages that may join it, marking them, and returns up to limit of those the worker
// does not have yet. may, if set, has the last word on each. changed is set when it marked any. Those offered already
// are offered again to a worker that starts over, also once the hire was given another model and takes no more in.
func (c *hire) steer(turn string, have []string, limit int, may func(job) (bool, error)) (out []job, changed bool, err error) {
	now := c.turnJob()
	if now == nil || turn != c.Turn || !c.turnScopeValid(*now) {
		return nil, false, nil
	}
	t, open := *now, c.opensSteering(turn)
	for i := range c.Pending {
		j := &c.Pending[i]
		if j.ID == t.ID || slices.Contains(have, j.ID) || !c.steered(*j) && !(open && c.joins(t, *j) && c.takesIn(t, *j) && c.fits(*j)) {
			continue
		}
		if may != nil {
			if ok, err := may(*j); err != nil {
				return nil, false, err
			} else if !ok {
				continue
			}
		}
		if !c.steered(*j) {
			j.Steer, j.Scope, changed = t.ID, t.Scope, true
		}
		if out = append(out, *j); len(out) == limit {
			break
		}
	}
	return out, changed, nil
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
// without those it has. It fails with errNoAgent once the turn, its worker, or its requester's membership is over. A
// message whose sender's own membership is over does not join: it is refused on its own turn.
func (r *runner) steerOffers(ctx context.Context, ch hire, token, turn string, have []string) ([]inputSpec, error) {
	preview := ch
	preview.Pending = slices.Clone(ch.Pending)
	given, _, err := preview.steer(turn, have, maxPending, nil)
	if err != nil || len(given) == 0 {
		return nil, err
	}
	// fenced returns those of given that may join now, and with mark keeps them on the record as offered.
	fenced := func(mark bool) (ok []job, err error) {
		err = r.updateHosted(ctx, token, false, func(p *hire, held corehost.Held) error {
			t := p.turnJob()
			if t == nil || t.ID != turn {
				return errNoAgent
			}
			// This locks the membership each goes by until the marks are kept.
			current := func(j job) (bool, error) {
				if j.MemberSince == "" {
					return true, nil
				}
				return held.Current(cmp.Or(j.KeyOwner, j.Requester), j.MemberSince, j.OrgKey)
			}
			for _, j := range p.senders(*t) {
				if member, err := current(j); err != nil {
					return err
				} else if !member {
					return errNoAgent
				}
			}
			var changed bool
			ok, changed, err = p.steer(turn, have, maxPending, func(j job) (bool, error) {
				if !slices.ContainsFunc(given, func(g job) bool { return g.ID == j.ID }) {
					return false, nil
				}
				return current(j)
			})
			if err != nil {
				return err
			}
			if !mark || !changed {
				return errNoChange
			}
			return nil
		})
		return ok, err
	}
	// Files are fetched only for a sender who is still a member, and fetching them can take a while, so the
	// membership is checked before it and again after.
	if slices.ContainsFunc(given, func(j job) bool { return len(j.Files) > 0 }) {
		if given, err = fenced(false); err != nil {
			return nil, err
		}
	}
	inputs := map[string]inputSpec{}
	for _, j := range given {
		inputs[j.ID] = r.input(ctx, j)
	}
	marked, err := fenced(true)
	if err != nil {
		return nil, err
	}
	out := make([]inputSpec, 0, len(marked))
	for _, j := range marked {
		out = append(out, inputs[j.ID])
	}
	return out, nil
}
