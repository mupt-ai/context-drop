package hires

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

func (e *Ext) handleCreate(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in hireapi.Settings
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	user, person := e.host.Person(c.Org, c.Machine)
	if (hireapi.IsSub(in.Provider) || canonicalPeople(in.People) == hireapi.PeopleOwner) && user == "" {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "sign in to bind a creator")
		return
	}
	by := maker{admin: true, user: user, name: cmp.Or(person, c.Machine), by: c.Machine}
	made, err := e.create(w, r, c.Org, in, by, func(draft hire) bool { return e.allowChange(w, r, c, draft, "create", binding("create", in)) })
	if !succeeded(w, err) {
		return
	}
	apps := e.addApps(r.Context(), c.Org, by.name, made)
	st, err := e.status(r.Context(), c.Org, made)
	if succeeded(w, err) {
		st.Apps = apps
		sdk.WriteJSON(w, http.StatusOK, st)
	}
}

// maker is who a hire is made for. admin is set for someone who may give it what is the org's: an owner in the
// console, or a machine, whose request an owner approves before it does.
type maker struct {
	user, name, by string
	admin          bool
}

// create makes a hire with in for m, once allowed says whoever asks may, or has answered them.
func (e *Ext) create(w http.ResponseWriter, r *http.Request, org string, in hireapi.Settings, m maker, allowed func(draft hire) bool) (hire, error) {
	// A server with no worker runs none: say so before asking for keys it would have no use for.
	if e.off() {
		return hire{}, errNoWorker
	}
	in.Name = strings.TrimSpace(in.Name)
	if !hireapi.ValidName(in.Name) {
		return hire{}, refuse("a hire's name is lowercase letters, digits, and dashes, like ops or sam")
	}
	if cur, err := e.lookup(org, in.Name); err == nil {
		return hire{}, refusal{http.StatusConflict, "exists", "the org has a hire named " + in.Name + " already (" + hireapi.Machine(cur.Name) + "); change it with `cdrop hire edit " + in.Name + "`"}
	} else if !errors.Is(err, errNoAgent) {
		return hire{}, err
	}
	if err := e.nameFree(org, in.Name); err != nil {
		return hire{}, err
	}
	draft := draft(in, m)
	if hireapi.IsSub(in.Provider) && !draft.CreatorEdits {
		return hire{}, refuse("a subscription requires payer control")
	}
	if err := e.useSavedComputerKey(org, &draft, in, true); err != nil {
		return hire{}, err
	}
	if err := e.apply(org, &draft, in, true); err != nil {
		return hire{}, err
	}
	if err := e.tryComputerKey(r.Context(), in); err != nil {
		return hire{}, err
	}
	if !allowed(draft) {
		return hire{}, errAnswered
	}
	allowModelCheck(w)
	mind, err := e.chooseModel(r.Context(), org, in, draft, m.user, true)
	if err != nil {
		return hire{}, err
	}
	draft.think(mind)
	err = e.change(org, func(st *orgState) error {
		if st.named(in.Name) != nil {
			return errTaken
		}
		if !in.PlanAt.IsZero() && hireapi.IsSub(draft.Provider) && !planUnchanged(st, draft.ModelFrom, draft.Model, in.PlanAt) {
			return errCredentialChanged
		}
		if draft.Front {
			st.clearFront()
		}
		delete(st.Retired, in.Name)
		st.Agents[in.Name] = &draft
		return nil
	})
	if err != nil {
		return hire{}, err
	}
	e.forget(org)
	e.host.Connection(r, org, m.by, "Hire "+in.Name, draft.Provider+" "+draft.Model.Model, true)
	e.host.Log().Info("hire made", "org", org, "agent", in.Name, "by", m.by)
	e.wake()
	e.waitRunning(r.Context(), org, in.Name, 5*time.Second)
	return draft, nil
}

// nameFree refuses a name that a person or group in the org goes by, or that means something else.
func (e *Ext) nameFree(org, name string) error {
	if name == "me" || name == "all" {
		return refuse("%s means something else; choose another name", name)
	}
	taken, err := e.host.Named(org, name)
	if err == nil && taken {
		return refusal{http.StatusConflict, "exists", "a person or group in the org is called " + name + "; choose another name"}
	}
	return err
}

// draft is a new hire of m's, before the settings are applied. Whoever pays for it alone controls it: only one
// that uses what is the org's is an administrator's to change.
func draft(in hireapi.Settings, m maker) hire {
	usesOrgs := in.SenderPlan || (in.Front != nil && *in.Front) || in.E2BSaved ||
		(!hireapi.IsSub(in.Provider) && (in.KeySaved || strings.TrimSpace(in.Key) == ""))
	c := hire{Name: in.Name, Session: newSession(), Owner: m.user, OwnerName: m.name, By: m.by, At: time.Now().UTC(), Machines: []string{}, Grants: 1}
	c.CreatorEdits = m.user != "" && (!m.admin || !usesOrgs)
	c.MemberConsole = in.SenderPlan
	c.PrivateHistory = m.user != "" && !in.SenderPlan
	c.OrgKeys = m.admin && !c.CreatorEdits
	return c
}

// allowModelCheck gives a request the time a model may take to answer.
func allowModelCheck(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
}

// addApps gives a new agent an app of its own at each source where the org can make one: people give it a
// channel by inviting the app there. One that fails leaves the agent made all the same, and its Messaging tab
// offers to make it.
func (e *Ext) addApps(ctx context.Context, org, by string, c hire) []hireapi.StatusApp {
	if c.ModelFrom == senderPlan {
		return nil
	}
	agent, name := c.id(org), c.Name
	var pending []hireapi.StatusApp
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
			pending = append(pending, hireapi.StatusApp{
				Kind:       s.Kind,
				Title:      cmp.Or(s.Title, s.Kind),
				Name:       cmp.Or(app.Name, name),
				InstallURL: app.InstallURL,
			})
		}
	}
	return pending
}

// waitRunning waits a moment for this server to have a hire up.
func (e *Ext) waitRunning(ctx context.Context, org, name string, d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if r := e.runner(org, name); r != nil && r.up() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
