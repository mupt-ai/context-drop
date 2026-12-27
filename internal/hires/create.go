package hires

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

func (e *Ext) handleCreate(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in Settings
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	user, person := e.host.Person(c.Org, c.Machine)
	if (isSub(in.Provider) || canonicalPeople(in.People) == PeopleOwner) && user == "" {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "sign in to bind a creator")
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	by := maker{admin: true, user: user, name: firstOf(person, c.Machine), by: c.Machine}
	if e.create(w, r, c.Org, in, by, func(draft hire) bool { return e.mayChange(w, r, c, draft, "create", in) }) {
		cur, err := e.get(c.Org, in.Name)
		if err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return
		}
		apps := e.addApps(r.Context(), c.Org, by.name, cur)
		st := e.status(c.Org, cur)
		st.Apps = apps
		extensionapi.WriteJSON(w, http.StatusOK, st)
	}
}

// A machine request requires a separate approval before it may use admin resources.
type maker struct {
	user, name, by string
	admin          bool
}

// create makes a hire with in for m, once allowed says whoever asks may. It reports whether
// it did; when not, it has answered the request.
func (e *Ext) create(w http.ResponseWriter, r *http.Request, org string, in Settings, m maker, allowed func(draft hire) bool) bool {
	// A server with no worker runs none: say so before asking for keys it would have no use for.
	if e.off() {
		noWorker(w)
		return false
	}
	in.Name = strings.TrimSpace(in.Name)
	if !validName(in.Name) {
		bad(w, "a hire's name is lowercase letters, digits, and dashes, like ops or sam")
		return false
	}
	if cur, err := e.lookup(org, in.Name); err == nil {
		extensionapi.WriteError(w, http.StatusConflict, "exists", fmt.Sprintf("the org has a hire named %s already (%s); change it with `cdrop hire edit %s`", in.Name, Machine(cur.Name), in.Name))
		return false
	} else if !errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return false
	}
	draft := &hire{Name: in.Name, Session: newSession(), Owner: m.user, OwnerName: m.name, By: m.by, At: time.Now().UTC()}
	// A fixed subscription can only be controlled by its payer. No grant
	// makes the hire speak as its creator or inherit their start rights.
	usesAdminResources := in.SenderPlan || (in.Front != nil && *in.Front) || in.E2BSaved ||
		(!isSub(in.Provider) && (in.KeySaved || strings.TrimSpace(in.Key) == ""))
	draft.CreatorEdits = m.user != "" && (!m.admin || !usesAdminResources)
	draft.MemberConsole = in.SenderPlan
	draft.PrivateHistory = m.user != "" && !in.SenderPlan
	draft.OrgKeys = m.admin && !draft.CreatorEdits
	draft.Machines = []string{}
	if isSub(in.Provider) && !draft.CreatorEdits {
		bad(w, "a subscription requires payer control")
		return false
	}
	if !e.computer(w, org, draft, in, true) {
		return false
	}
	if err := e.apply(org, draft, in, true); err != nil {
		refused(w, err)
		return false
	}
	if !e.computerKeyWorks(w, r, in) {
		return false
	}
	if !allowed(*draft) {
		return false
	}
	model, sealed, from, ok := e.model(w, r, org, in, *draft, m.user, true)
	if !ok {
		return false
	}
	draft.KeySealed, draft.ModelFrom = sealed, from
	if sealed != "" || from != "" {
		draft.Model = model
	}
	if isSub(model.Provider) && model.Credential != "" {
		draft.PersonalPlanAt = in.PlanAt.UTC()
	}
	err := e.change(org, func(st *orgState) error {
		if st.named(in.Name) != nil {
			return errTaken
		}

		if !in.PlanAt.IsZero() && isSub(model.Provider) && !planUnchanged(st, from, model, in.PlanAt) {
			return errCredentialChanged
		}
		if draft.Front {
			for _, o := range st.Agents {
				o.Front = false
			}
		}
		delete(st.Retired, in.Name)
		st.Agents[in.Name] = draft
		return nil
	})
	if errors.Is(err, errTaken) {
		extensionapi.WriteError(w, http.StatusConflict, "exists", err.Error())
		return false
	}
	if err != nil {
		return credsChanged(w, err)
	}
	e.forget(org)
	e.host.Connection(r, org, m.by, "Hire "+in.Name, model.Provider+" "+model.Model, true)
	e.host.Log().Info("hire made", "org", org, "agent", in.Name, "by", m.by)
	e.wake()
	e.waitRunning(r.Context(), org, in.Name, 5*time.Second)
	return true
}

// addApps gives a new agent an app of its own at each source where the org can make one: people give it a
// channel by inviting the app there. One that fails leaves the agent made all the same, and its Messaging tab
// offers to make it.
func (e *Ext) addApps(ctx context.Context, org, by string, c hire) []StatusApp {
	if c.ModelFrom == senderPlan {
		return nil
	}
	agent, name := c.id(org), c.Name
	var pending []StatusApp
	for _, s := range e.host.Sources(ctx, org, agent) {
		if !s.Ready || len(s.Apps) > 0 {
			continue
		}
		app, err := e.host.AddApp(ctx, s.Kind, org, by, agent, name)
		if err != nil {
			e.host.Log().Warn("hire: its app was not made", "org", org, "agent", name, "source", s.Kind, "err", err)
			continue
		}
		if !app.Installed && app.InstallURL != "" {
			pending = append(pending, StatusApp{
				Kind:       s.Kind,
				Title:      firstOf(s.Title, s.Kind),
				Name:       firstOf(app.Name, name),
				InstallURL: app.InstallURL,
			})
		}
	}
	return pending
}

// waitRunning waits a moment for this server to have a hire up.
func (e *Ext) waitRunning(ctx context.Context, org, name string, d time.Duration) {
	if e.off() {
		return
	}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if r := e.runner(org, name); r != nil {
			if up, _ := r.state(); up {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
}
