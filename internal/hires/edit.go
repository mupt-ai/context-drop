package hires

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

func (e *Ext) handleEdit(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in Settings
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	cur, err := e.lookup(c.Org, in.Name)
	if errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no hire named %s (`cdrop hire list`)", in.Name))
		return
	} else if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	who, _ := e.host.Person(c.Org, c.Machine)
	if e.edit(w, r, c.Org, cur, in, who, func() bool { return e.mayChange(w, r, c, cur, "edit", in) }) {
		e.answer(w, c.Org, cur.Name)
	}
}

// edit changes cur, one of the org's hires, by in, once allowed says whoever asks may. who is the
// person asking, whose saved credentials it may be put on. It reports whether it did; when not, it has answered
// the request.
func (e *Ext) edit(w http.ResponseWriter, r *http.Request, org string, cur hire, in Settings, who string, allowed func() bool) bool {
	draft := cur
	draft.Machines, draft.Channels = slices.Clone(cur.Machines), slices.Clone(cur.Channels)
	if !e.computer(w, org, &draft, in, false) {
		return false
	}
	if err := e.apply(org, &draft, in, false); err != nil {
		refused(w, err)
		return false
	}
	if !e.computerKeyWorks(w, r, in) {
		return false
	}
	if !allowed() {
		return false
	}
	model, sealed, from, ok := e.model(w, r, org, in, cur, who, false)
	if !ok {
		return false
	}
	// The key it had, sealed again for the model it names, is the one it has: it is kept as it was, so that
	// nothing reads it as a new key.
	if sealed != cur.KeySealed && sealed != "" && cur.KeySealed != "" && strings.TrimSpace(in.Key) == "" {
		was, err1 := e.host.Unseal(cur.KeySealed)
		now, err2 := e.host.Unseal(sealed)
		if err1 == nil && err2 == nil && was == now {
			sealed = cur.KeySealed
		}
	}
	// The same E2B key given again seals differently each time, and is no move to another account.
	if draft.E2BSealed != cur.E2BSealed && cur.E2BSealed != "" && draft.E2BSealed != "" {
		was, err1 := e.host.Unseal(cur.E2BSealed)
		now, err2 := e.host.Unseal(draft.E2BSealed)
		if err1 == nil && err2 == nil && was == now {
			draft.E2BSealed = cur.E2BSealed
		}
	}
	// Its computer moves when the key it is on is another one, wherever each is kept: its own, a saved one, or
	// the server's.
	moved := draft.E2BSealed != cur.E2BSealed || draft.E2BFrom != cur.E2BFrom
	if moved {
		was, err1 := e.e2bKey(org, cur)
		now, err2 := e.e2bKey(org, draft)
		// A key that could not be read may be the same one: the computer is not thrown away for it.
		for _, err := range []error{err1, err2} {
			if errors.Is(err, errUnread) {
				extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
				return false
			}
		}
		moved = !(err1 == nil && err2 == nil && was == now)
	}
	tools := e.catalog(r.Context(), org)
	in.Allow, in.Deny = tools.expandTools(in.Allow), tools.expandTools(in.Deny)
	defDenied := cur.defaultDeniedTools(tools)
	// A computer taken away, or moved to another E2B account, is thrown away.
	drop := false
	switch {
	case in.sharedPayer != "":
		draft.SharedPlanAt, draft.PersonalPlanAt = in.PlanAt.UTC(), time.Time{}
	case isSub(model.Provider) && model.Credential != "" && !in.PlanAt.IsZero():
		draft.PersonalPlanAt, draft.SharedPlanAt = in.PlanAt.UTC(), time.Time{}
	case !isSub(model.Provider) || model.Credential == "" && !in.PlanAt.IsZero():
		draft.SharedPlanAt, draft.PersonalPlanAt = time.Time{}, time.Time{}
	}
	errBusy := errors.New("Wait for outstanding messages to finish before switching subscriptions.")
	errChanged := errors.New("billing or grants changed during validation")
	err := e.change(org, func(st *orgState) error {
		ch := st.Agents[cur.Name]
		if ch == nil || ch.Session != cur.Session {
			return errRemade // what was changed is gone
		}
		// A provider check can take minutes. Do not restore a disconnected
		// payer, or overwrite a newer machine revocation with a stale list.
		if ch.thinking() != cur.thinking() || ch.E2BFrom != cur.E2BFrom || ch.E2BSealed != cur.E2BSealed || ch.Sandbox != cur.Sandbox ||
			(in.Machines != nil && !slices.Equal(ch.Machines, cur.Machines)) {
			return errChanged
		}
		at := in.PlanAt
		if at.IsZero() && model.Credential != "" && isSub(model.Provider) && (in.Model != (Model{}) || in.KeySaved) {
			at = draft.PersonalPlanAt
			if at.IsZero() {
				at = draft.SharedPlanAt
			}
		}
		if !at.IsZero() && isSub(model.Provider) && !planUnchanged(st, from, model, at) {
			return errChanged
		}
		if (isSub(ch.Provider) || isSub(model.Provider)) &&
			ch.thinking() != (thinking{model, sealed, from, draft.SharedPlanAt, draft.PersonalPlanAt}) &&
			(len(ch.Pending) != 0 || ch.Turn != "" || ch.Unsettled != "") {
			return errBusy
		}
		if in.Front != nil && *in.Front {
			for _, other := range st.Agents {
				other.Front = false
			}
		}
		// What its server keeps as it runs, and its apps' keys, are the row's now, not the copy's from before
		// the checks above.
		pending, convos, failed, host := ch.Pending, ch.Convos, ch.Failed, ch.Host
		turn, keys, done := ch.Turn, ch.APIKeys, ch.APIDone
		drop = ch.Sandbox && (!draft.Sandbox || moved)
		// A model check may have raced a revocation. Never reinstate stale grants.
		if in.Machines == nil {
			draft.Machines = ch.Machines
		}
		if in.People == "" {
			draft.People = ch.People
		}
		if in.Front == nil {
			draft.Front = ch.Front
		}
		if in.Channels == nil {
			draft.Channels, draft.ChannelNames = ch.Channels, ch.ChannelNames
		}
		if in.Repos == nil {
			draft.Repos = ch.Repos
		}
		applyToolChanges(ch, in, defDenied)
		draft.Denied, draft.EnabledWrites = ch.Denied, ch.EnabledWrites
		draft.MachineAccess = ch.MachineAccess
		draft.Names = ch.Names // A rename may have committed during the model checks.
		draft.Unsettled, draft.UnsettledScope = ch.Unsettled, ch.UnsettledScope
		draft.Scopes = ch.Scopes
		draft.ScopeGeneration, draft.Archived = ch.ScopeGeneration, ch.Archived
		draft.PaidHistory = ch.PaidHistory
		*ch = draft
		ch.Pending, ch.Convos, ch.Failed, ch.Host = pending, convos, failed, host
		ch.Turn, ch.APIKeys, ch.APIDone = turn, keys, done
		ch.KeySealed, ch.ModelFrom = sealed, from
		ch.Model = Model{}
		if sealed != "" || from != "" || untaken(model.Provider) {
			ch.Model = model
		}
		// Why its model failed is said of the model it had: another, or a key given for it, which was tried
		// before it was kept, has not failed yet. Its next message says how that one fares. The key it had,
		// sealed again for the model it names, is no new key.
		if ch.thinking() != cur.thinking() || strings.TrimSpace(in.Key) != "" {
			ch.Failed = ""
		}
		return nil
	})
	if err == nil && in.Repos != nil {
		e.host.ForgetRepoAgent(org, cur.workerKey())
	}
	if err == nil && drop {
		e.throwAway(org, cur)
	}
	if errors.Is(err, errBusy) {
		extensionapi.WriteError(w, http.StatusConflict, "busy", errBusy.Error())
		return false
	}
	if errors.Is(err, errChanged) {
		extensionapi.WriteError(w, http.StatusConflict, "conflict", "The hire's settings changed. Reload before editing again.")
		return false
	}
	if errors.Is(err, errRemade) {
		extensionapi.WriteError(w, http.StatusConflict, "conflict", cur.Name+" was removed and made again while it was being changed; change the new one")
		return false
	}
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return false
	}
	e.forget(org)
	return true
}

// mayChange reports whether the caller may make a change to a hire, and when not, has answered: a
// person's own hire is theirs to change, and the org's waits for an owner's approval once the org has
// an owner.
func (e *Ext) mayChange(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, ch hire, action string, in Settings) bool {
	return e.allowChange(w, r, c, ch, action, binding(action, in))
}

func (e *Ext) allowChange(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, ch hire, action, what string) bool {
	if ch.CreatorEdits {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != ch.Owner {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's hire; only they change it, from a machine they added", ch.Name, firstOf(ch.OwnerName, "someone else")))
			return false
		}
		return true
	}
	return e.host.Approved(w, r, c, Name+"."+action, what)
}
