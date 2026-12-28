package hires

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

var (
	errBusy    = refusal{http.StatusConflict, "busy", "Wait for outstanding messages to finish before switching subscriptions."}
	errChanged = refusal{http.StatusConflict, "conflict", "The hire's settings changed. Reload before editing again."}
	errRemade  = refusal{http.StatusConflict, "conflict", "the hire was removed and made again while it was being changed; change the new one"}
)

func (e *Ext) handleEdit(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in hireapi.Settings
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	cur, err := e.hireNamed(c.Org, in.Name)
	if !succeeded(w, err) {
		return
	}
	who, _ := e.host.Person(c.Org, c.Machine)
	err = e.edit(w, r, c.Org, cur, in, who, func() bool { return e.allowChange(w, r, c, cur, "edit", binding("edit", in)) })
	if succeeded(w, err) {
		e.answer(w, r, c.Org, cur.Name)
	}
}

// edit changes cur, one of the org's hires, by in, once allowed says whoever asks may, or has answered them. who is
// the person asking, whose subscriptions it may be put on.
func (e *Ext) edit(w http.ResponseWriter, r *http.Request, org string, cur hire, in hireapi.Settings, who string, allowed func() bool) error {
	draft := cur
	if err := e.useSavedComputerKey(org, &draft, in, false); err != nil {
		return err
	}
	if err := e.apply(org, &draft, in, false); err != nil {
		return err
	}
	if err := e.tryComputerKey(r.Context(), in); err != nil {
		return err
	}
	if !allowed() {
		return errAnswered
	}
	allowModelCheck(w)
	mind, err := e.chooseModel(r.Context(), org, in, cur, who, false)
	if err != nil {
		return err
	}
	moved, err := e.computerMoves(org, cur, draft)
	if err != nil {
		return err
	}
	tools := e.catalog(r.Context(), org)
	drop := false
	err = e.change(org, func(st *orgState) error {
		ch := st.Agents[cur.Name]
		if ch == nil || ch.Session != cur.Session {
			return errRemade
		}
		// Trying a model can take minutes. What was changed meanwhile is not undone: a payer who disconnected, or a
		// machine that was taken away.
		if ch.thinking() != cur.thinking() || ch.E2BFrom != cur.E2BFrom || ch.E2BSealed != cur.E2BSealed || ch.Sandbox != cur.Sandbox ||
			(in.Machines != nil && !slices.Equal(ch.Machines, cur.Machines)) {
			return errChanged
		}
		if !planStands(in, st, mind) {
			return errChanged
		}
		if (hireapi.IsSub(ch.Provider) || hireapi.IsSub(mind.model.Provider)) && ch.thinking() != mind &&
			(len(ch.Pending) != 0 || ch.Turn != "" || ch.Unsettled != "") {
			return errBusy
		}
		if in.Front != nil && *in.Front {
			st.clearFront()
		}
		drop = ch.Sandbox && moved
		if err := ch.applyTools(tools, in, false); err != nil {
			return err
		}
		ch.take(in, draft)
		// The last failure was of the model or key it had. A new one was tried just now, and has not failed yet.
		if ch.thinking() != mind || strings.TrimSpace(in.Key) != "" {
			ch.Failed = ""
		}
		ch.think(mind)
		return nil
	})
	if err != nil {
		return err
	}
	if in.Repos != nil {
		e.host.ForgetRepoAgent(org, cur.workerKey())
	}
	if drop {
		e.throwAway(org, cur)
	}
	e.forget(org)
	return nil
}

// take copies from draft the settings that in names, and leaves the others, which may have changed since draft was made.
func (c *hire) take(in hireapi.Settings, draft hire) {
	c.E2BSealed, c.E2BFrom, c.Sandbox = draft.E2BSealed, draft.E2BFrom, draft.Sandbox
	if in.Machines != nil {
		c.Machines = draft.Machines
	}
	if in.People != "" {
		c.People = draft.People
	}
	if in.Repos != nil {
		c.Repos = draft.Repos
	}
	if in.Channels != nil {
		c.Channels, c.ChannelNames = draft.Channels, draft.ChannelNames
	}
	if in.Prompt != nil {
		c.Prompt = draft.Prompt
	}
	if in.Front != nil {
		c.Front = draft.Front
	}
}

// planStands reports whether the sign-in the settings put a hire on is still the one that was confirmed.
func planStands(in hireapi.Settings, st *orgState, mind thinking) bool {
	at := in.PlanAt
	if at.IsZero() && mind.model.Credential != "" && (in.Model != (hireapi.Model{}) || in.KeySaved) {
		at = mind.personalPlanAt
		if at.IsZero() {
			at = mind.sharedPlanAt
		}
	}
	return at.IsZero() || !hireapi.IsSub(mind.model.Provider) || planUnchanged(st, mind.fromWho, mind.model, at)
}

// computerMoves reports whether draft is on another E2B account than cur. The computer cur has does not move with it,
// and is thrown away.
func (e *Ext) computerMoves(org string, cur, draft hire) (bool, error) {
	if draft.E2BSealed == cur.E2BSealed && draft.E2BFrom == cur.E2BFrom {
		return false, nil
	}
	was, wasErr := e.e2bKey(org, cur)
	now, nowErr := e.e2bKey(org, draft)
	// A key that could not be read may be the same one: the computer is not thrown away for it.
	if err := errors.Join(wasErr, nowErr); errors.Is(err, errUnread) {
		return false, err
	}
	return wasErr != nil || nowErr != nil || was != now, nil
}

// allowChange reports whether the caller may change a hire, and when not, has answered: a person's own hire is
// theirs to change, and the org's waits for an owner's approval of what once the org has an owner.
func (e *Ext) allowChange(w http.ResponseWriter, r *http.Request, c sdk.Caller, ch hire, action, what string) bool {
	return e.owns(w, c, ch) && (ch.CreatorEdits || e.host.Approved(w, r, c, Name+"."+action, what))
}

// owns reports whether ch is the caller's to change, or the org's, and when it is another person's, has answered.
func (e *Ext) owns(w http.ResponseWriter, c sdk.Caller, ch hire) bool {
	user, _ := e.host.Person(c.Org, c.Machine)
	if !ch.CreatorEdits || user != "" && user == ch.Owner {
		return true
	}
	sdk.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's hire; only they change it, from a machine they added", ch.Name, cmp.Or(ch.OwnerName, "someone else")))
	return false
}
