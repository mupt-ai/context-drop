package hires

import (
	"context"
	"errors"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/corehost"
)

// A message arriving while a hire works on another may join that turn over the
// worker WebSocket when it shares the exact same authority (requester, membership,
// source, and no app or sender grant). Messages join in FIFO order: the first
// incompatible input blocks later ones behind it. Offered inputs keep job.Steer
// until a worker receipt confirms admission; unconfirmed offers return to waiting.

// steerable reports whether waiting may join the turn the hire is on.
func steerable(turn, waiting job) bool {
	return turn.Grant == nil && waiting.Grant == nil && turn.API == nil && waiting.API == nil &&
		waiting.OrgKey == turn.OrgKey && waiting.KeyOwner == turn.KeyOwner &&
		waiting.Requester == turn.Requester && waiting.MemberSince == turn.MemberSince && waiting.Sender == turn.Sender && waiting.Tries == 0 &&
		(turn.OrgKey != "" || turn.Requester != "" || turn.Sender != "")
}

// steered reports whether j was handed to the turn the hire is on now.
func (c hire) steered(j job) bool { return j.Steer != "" && j.Steer == c.Turn }

// taken reports whether the hire has taken in a waiting message: started on it, or handed it to the turn
// it is on.
func (c hire) taken(j job) bool { return j.Tries > 0 || c.steered(j) }

func (c *hire) opensSteering(turn string) bool {
	t := c.turnJob()
	return t != nil && (t.Scope == "" || c.inputScope(*t) == t.Scope) && turn == c.Turn && c.ModelFrom != senderPlan && t.Grant == nil && t.API == nil
}

// steer hands the turn the messages that may join it, marking them, and returns those handed to it that the worker
// does not have yet. turn is the turn the worker asks for: once the hire is on another, nothing joins.
// changed is set when it marked any.
func (c *hire) steer(turn string, have []string) (out []job, changed bool) {
	if !c.opensSteering(turn) {
		return nil, false
	}
	t := c.turnJob()
	ready := c.runnable()
	for i := range c.Pending {
		j := &c.Pending[i]
		if len(ready) == 0 || j.ID != ready[0].ID {
			continue
		}
		ready = ready[1:]
		switch {
		case j.ID == t.ID:
			continue
		case steerable(*t, *j) && (t.Scope == "" || c.inputScope(*j) == t.Scope) && (j.Scope == "" || j.Scope == t.Scope):
			if !c.steered(*j) {
				j.Steer, j.Scope, changed = t.ID, t.Scope, true
			}
		default:
			// Messages keep their order: what came after this one waits behind it.
			return out, changed
		}
		if !slices.Contains(have, j.ID) {
			out = append(out, *j)
		}
	}
	return out, changed
}

// settle applies how a turn ended to the messages handed to it: those the worker says the conversation took are
// done with along with it, and the rest wait for turns of their own.
func (c *hire) settle(turn string, steered []string) {
	c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.Steer == turn && slices.Contains(steered, p.ID) })
	for i := range c.Pending {
		if c.Pending[i].Steer == turn {
			c.Pending[i].Steer = ""
		}
	}
}

// steerSpec is a message as the worker steers it into a turn.
type steerSpec struct {
	ID     string      `json:"id"`
	Text   string      `json:"text"`
	Images []imageSpec `json:"images,omitempty"`
}

func steerTopic(org, name string) string { return "hires/" + org + "/" + name }

func (r *runner) steerOffers(ctx context.Context, ch hire, token, turn string, have []string) ([]steerSpec, error) {
	// Fast check on the already-fetched snapshot before opening a write transaction.
	preview := ch
	preview.Pending = slices.Clone(ch.Pending)
	if offered, changed := preview.steer(turn, have); len(offered) == 0 && !changed {
		return nil, nil
	}
	var given []job
	fenced := func(mark bool) error {
		var st orgState
		err := r.e.host.UpdateAsHostWithMembership(ctx, Name, r.org, Machine(r.name), token, &st, func(check corehost.CheckMembership) error {
			p := st.Agents[r.name]
			if p == nil || !p.hosts(token) {
				return errNoAgent
			}
			r.e.bindPolicy(st, p)
			if !p.opensSteering(turn) {
				return errNoAgent
			}
			t := p.turnJob() // all eligible offers share this authority
			if t.MemberSince != "" {
				if ok, err := check(firstOf(t.KeyOwner, t.Requester), t.MemberSince, t.OrgKey); err != nil {
					return err
				} else if !ok {
					return errNoAgent
				}
			}
			if mark {
				var changed bool
				if given, changed = p.steer(turn, have); changed {
					return nil
				}
			}
			return errNoChange
		})
		if errors.Is(err, errNoChange) {
			return nil
		}
		return err
	}
	if err := fenced(true); err != nil {
		return nil, err
	}
	fetched := false
	out := make([]steerSpec, 0, len(given))
	for _, j := range given {
		s := steerSpec{ID: j.ID, Text: j.Text}
		if len(j.Files) > 0 {
			fetched = true
			var notes []string
			s.Images, notes = r.e.attached(ctx, r.org, ch.id(r.org), j)
			if len(notes) > 0 {
				s.Text += "\n\n" + strings.Join(notes, "\n")
			}
		}
		out = append(out, s)
	}
	if fetched {
		if err := fenced(false); err != nil {
			return nil, err
		}
	}
	return out, nil
}
