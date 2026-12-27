package hires

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/pool"
)

// A message that comes while the hire works on another may join that turn rather than wait for it to
// end: pi-durable steers it into the running work after the current tool round. The worker running the turn subscribes
// this server to such messages while the turn runs, since only it holds the conversation open, and
// any server answers it from the hire's record.
//
// A message joins a turn only when the turn would give it exactly what its own turn would: the same requester, so
// the tools act for the same person (toolCaller), and no app on either side, so an app's message keeps its key's
// tools and its own conversation, and a person's never reaches message_app. Messages join in the order they came:
// the first one that may not stops the rest behind it, which wait for turns of their own.
//
// Nothing is lost or answered twice when the turn and a steer race. A message handed to a turn is marked with it
// (job.Steer) and stays on the record until the worker's answer for the turn says the conversation took it; one it
// did not take goes back to waiting when the turn is finished, for a turn of its own. The worker submits a message
// under its ID whether it is steered or has a turn of its own, and pi-durable takes a request ID once: a message the
// conversation took before a worker or server stopped is found again, not given to the model twice, and one it took
// back before the model saw it is submitted again under the next ID after it (the worker's admission).

// steerable reports whether waiting may join the turn the hire is on: no app or sender grant, the same
// requester and membership, and never started on its own.
func steerable(turn, waiting job) bool {
	return turn.Grant == nil && waiting.Grant == nil && turn.API == nil && waiting.API == nil &&
		waiting.OrgKey == turn.OrgKey && waiting.KeyOwner == turn.KeyOwner &&
		waiting.Requester == turn.Requester && waiting.MemberSince == turn.MemberSince && waiting.Sender == turn.Sender && waiting.Tries == 0 &&
		(turn.OrgKey != "" || turn.Requester != "" || (turn.Sender != "" && turn.Sender == waiting.Sender))
}

// steered reports whether j was handed to the turn the hire is on now.
func (c hire) steered(j job) bool { return j.Steer != "" && j.Steer == c.Turn }

// taken reports whether the hire has taken in a waiting message: started on it, or handed it to the turn
// it is on.
func (c hire) taken(j job) bool { return j.Tries > 0 || c.steered(j) }

func (c *hire) opensSteering(turn string) bool {
	t := c.turnJob()
	return t != nil && (t.Scope == "" || c.inputScope(*t) == t.Scope) && turn != "" && turn == c.Turn && c.ModelFrom != senderPlan && t.Grant == nil && t.API == nil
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

type steerSubscription struct {
	Turn string   `json:"turn"`
	Have []string `json:"have"`
}

// handleSteer streams offers after the queue transaction commits. Subscribe before reading
// the queue so a message committed during connection setup or reconnect cannot be missed.
func (e *Ext) handleSteer(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !pool.IsAgentMachine(c.Machine) {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "only a hire takes messages into its turn")
		return
	}
	var in steerSubscription
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	name := strings.TrimPrefix(c.Machine, pool.AgentPrefix)
	wake, stop := e.host.WatchSignal(steerTopic(c.Org, name))
	defer stop()
	ctx, cancel := context.WithTimeout(r.Context(), e.steerWindow())
	defer cancel()
	ctrl := http.NewResponseController(w)
	// The ordinary HTTP write timeout is shorter than an eligible turn may run.
	_ = ctrl.SetWriteDeadline(time.Time{})
	first := true
	for {
		messages, err := e.steerOffers(ctx, c.Org, name, r.Header.Get("Authorization"), in)
		if err != nil {
			if first {
				if errors.Is(err, errNoAgent) {
					extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
				} else {
					extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", "could not read steering offers")
				}
			}
			return
		}
		if first || len(messages) > 0 {
			if first {
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.Header().Set("Cache-Control", "no-store, no-transform")
				w.Header().Set("X-Accel-Buffering", "no")
				first = false
			}
			_ = ctrl.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if json.NewEncoder(w).Encode(messages) != nil || ctrl.Flush() != nil {
				return
			}
			_ = ctrl.SetWriteDeadline(time.Time{})
			for _, m := range messages {
				in.Have = append(in.Have, m.ID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}

func (e *Ext) steerOffers(ctx context.Context, org, name, auth string, in steerSubscription) ([]steerSpec, error) {
	// Mark offers before publishing, so reconnects and turn retries can recover them.
	ch, err := e.get(org, name)
	if err == nil && (!ch.hosts(auth) || !ch.opensSteering(in.Turn)) {
		err = errNoAgent
	}
	var given []job
	if err == nil {
		var changed bool
		if given, changed = ch.steer(in.Turn, in.Have); changed {
			var st orgState
			err = e.host.UpdateAsHostWithMembership(ctx, Name, org, Machine(name), strings.TrimPrefix(auth, "Bearer "), &st, func(check corehost.CheckMembership) error {
				p := st.Agents[name]
				if p == nil || !p.hosts(auth) {
					return errNoAgent
				}
				e.bindPolicy(st, p)
				if !p.opensSteering(in.Turn) {
					return errNoAgent
				}
				// All eligible jobs share the turn's requester and epoch. Lock that
				// membership through commit, not just before waiting for the hire row.
				if t := p.turnJob(); t != nil && t.MemberSince != "" {
					who := firstOf(t.KeyOwner, t.Requester)
					if ok, err := check(who, t.MemberSince, t.OrgKey); err != nil {
						return err
					} else if !ok {
						return errNoAgent
					}
				}
				if given, changed = p.steer(in.Turn, in.Have); !changed {
					return errNoChange
				}
				return nil
			})
			if errors.Is(err, errNoChange) {
				err = nil
			}
		}
	}
	if err != nil {
		return nil, err
	}
	// A replay may not have written. Recheck after potentially slow attachment reads as well.
	current := func() error {
		if len(given) == 0 {
			return nil
		}
		ok, err := e.currentMember(org, given[0])
		if err == nil && !ok {
			return errNoAgent
		}
		return err
	}
	if err := current(); err != nil {
		return nil, err
	}
	fetched := false
	out := make([]steerSpec, 0, len(given))
	for _, j := range given {
		s := steerSpec{ID: j.ID, Text: j.Text}
		if len(j.Files) > 0 {
			fetched = true
			var notes []string
			s.Images, notes = e.attached(ctx, org, ch.id(org), j)
			if len(notes) > 0 {
				s.Text += "\n\n" + strings.Join(notes, "\n")
			}
		}
		out = append(out, s)
	}
	if fetched {
		latest, err := e.get(org, name)
		if err != nil || !latest.hosts(auth) || !latest.opensSteering(in.Turn) {
			return nil, errNoAgent
		}
		if err := current(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// steerWindow is how much of a turn's time messages may join it in: a turn that took them in later could run out of
// time on them, and be stopped with them.
func (e *Ext) steerWindow() time.Duration { return e.turnTimeout() / 2 }
