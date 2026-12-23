package hires

import (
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
// end: pi-durable steers it into the running work after the current tool round. The worker running the turn asks
// this server for such messages while the turn runs (handleSteer), since only it holds the conversation open, and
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
		waiting.Requester == turn.Requester && waiting.MemberSince == turn.MemberSince && waiting.Tries == 0
}

// steered reports whether j was handed to the turn the hire is on now.
func (c hire) steered(j job) bool { return j.Steer != "" && j.Steer == c.Turn }

// taken reports whether the hire has taken in a waiting message: started on it, or handed it to the turn
// it is on.
func (c hire) taken(j job) bool { return j.Tries > 0 || c.steered(j) }

// steer hands the turn the messages that may join it, marking them, and returns those handed to it that the worker
// does not have yet. turn is the turn the worker asks for: once the hire is on another, nothing joins.
// changed is set when it marked any.
func (c *hire) steer(turn string, have []string) (out []job, changed bool) {
	t := c.turnJob()
	if t == nil || turn == "" || turn != c.Turn || c.ModelFrom == senderPlan || t.Grant != nil || t.API != nil {
		return nil, false
	}
	for i := range c.Pending {
		j := &c.Pending[i]
		switch {
		case j.ID == t.ID:
			continue
		case steerable(*t, *j):
			if !c.steered(*j) {
				j.Steer, changed = t.ID, true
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

// handleSteer gives the worker running a hire's turn the messages that may join it, as the hire
// agent, as handleTool runs its tools.
func (e *Ext) handleSteer(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !pool.IsAgentMachine(c.Machine) {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "only a hire takes messages into its turn")
		return
	}
	var in struct {
		Turn string   `json:"turn"`
		Have []string `json:"have"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	name := strings.TrimPrefix(c.Machine, pool.AgentPrefix)
	auth := r.Header.Get("Authorization")
	// The worker asks every few seconds, and mostly nothing has come: the record is written only when a message
	// joins the turn.
	ch, err := e.get(c.Org, name)
	if err == nil && !ch.hosts(auth) {
		err = errNoAgent
	}
	var given []job
	if err == nil {
		var changed bool
		if given, changed = ch.steer(in.Turn, in.Have); changed {
			var st orgState
			err = e.host.UpdateWithMembership(r.Context(), Name, c.Org, &st, func(check corehost.CheckMembership) error {
				p := st.Agents[name]
				if p == nil || !p.hosts(auth) || p.Turn != in.Turn {
					return errNoAgent
				}
				// All eligible jobs share the turn's requester and epoch. Lock that
				// membership through commit, not just before waiting for the hire row.
				if t := p.turnJob(); t != nil && t.MemberSince != "" {
					if ok, err := check(t.Requester, t.MemberSince); err != nil {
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
	switch {
	case errors.Is(err, errNoAgent):
		// The worker asks no more: this server no longer has the agent run here, or it is gone.
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
		return
	case err != nil:
		extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return
	}
	// Replays may not have written anything. Check them too, and recheck
	// after potentially slow attachment fetches before disclosing the input.
	current := func() bool {
		if len(given) == 0 {
			return true
		}
		ok, err := e.currentMember(c.Org, given[0])
		if err != nil {
			extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
			return false
		}
		if !ok {
			extensionapi.WriteError(w, http.StatusNotFound, "not_found", errNoAgent.Error())
		}
		return ok
	}
	if !current() {
		return
	}
	fetched := false
	out := make([]steerSpec, 0, len(given))
	for _, j := range given {
		s := steerSpec{ID: j.ID, Text: j.Text}
		if len(j.Files) > 0 {
			fetched = true
			var notes []string
			s.Images, notes = e.attached(r.Context(), c.Org, ch.id(c.Org), j)
			if len(notes) > 0 {
				s.Text += "\n\n" + strings.Join(notes, "\n")
			}
		}
		out = append(out, s)
		if fetched {
			// The worker waits a minute at most, and asks for all of it again after that. Fetching and transcribing
			// one message's files may take half of it (attachmentWait), so what came behind joins when it next asks.
			break
		}
	}
	if fetched && !current() {
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"messages": out})
}

// steerWindow is how much of a turn's time messages may join it in: a turn that took them in later could run out of
// time on them, and be stopped with them.
func (e *Ext) steerWindow() time.Duration { return e.turnTimeout() / 2 }
