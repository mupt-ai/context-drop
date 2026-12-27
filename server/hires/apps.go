package hires

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// handleApp gives a hire an app of its own at each place it has none and the org can make one, as `create`
// does for a new hire, and says where the ones it has are approved. Asked to remove, it deletes them. Only
// making or deleting one is a change to the hire: a link to approve one it already has is given for the asking.
func (e *Ext) handleApp(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in hireapi.AppRequest
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	cur, err := e.hireNamed(c.Org, in.Name)
	if !succeeded(w, err) {
		return
	}
	if cur.ModelFrom == senderPlan {
		bad(w, needConsent)
		return
	}
	ctx, agent := r.Context(), cur.id(c.Org)
	sources := e.host.Sources(ctx, c.Org, agent)
	if in.On = strings.TrimSpace(in.On); in.On != "" {
		sources = slices.DeleteFunc(sources, func(s sdk.AgentSource) bool {
			return s.Kind != in.On && !strings.EqualFold(s.Title, in.On)
		})
	}
	if len(sources) == 0 {
		if in.On != "" {
			bad(w, "this server reaches nobody on %s", in.On)
		} else {
			bad(w, "this server has no extension that gives a hire an app")
		}
		return
	}
	changes := slices.ContainsFunc(sources, func(s sdk.AgentSource) bool {
		if in.Remove {
			return len(s.Apps) > 0
		}
		return s.Ready && len(s.Apps) == 0
	})
	// What is approved is what this call does, by name: the apps it deletes, and where it makes one. The
	// approved call is this one sent again, which reads the apps again, so one whose apps changed while it
	// waited for an owner does something else, and is asked for again.
	var does []string
	for _, s := range sources {
		switch {
		case in.Remove:
			for _, a := range s.Apps {
				does = append(does, "-"+s.Kind+"/"+a.Name)
			}
		case s.Ready && len(s.Apps) == 0:
			does = append(does, "+"+s.Kind)
		}
	}
	slices.Sort(does)
	what := fmt.Sprintf("%s app on=%s remove=%t %s", agent, in.On, in.Remove, strings.Join(does, " "))
	if (cur.CreatorEdits || changes) && !e.allowChange(w, r, c, cur, "edit", what) {
		return
	}
	_, person := e.host.Person(c.Org, c.Machine)
	out := []hireapi.HireApp{}
	for _, s := range sources {
		at := hireapi.HireApp{Kind: s.Kind, Title: cmp.Or(s.Title, s.Kind)}
		switch {
		case in.Remove:
			for _, a := range s.Apps {
				at.Name, at.Removed, at.Failed = a.Name, true, ""
				if err := e.host.RemoveApp(ctx, s.Kind, c.Org, agent, a.Name); err != nil {
					at.Removed, at.Failed = false, oneLine(err.Error(), 300)
				}
				out = append(out, at)
			}
		case len(s.Apps) > 0:
			for _, a := range s.Apps {
				at.Name, at.InstallURL = a.Name, approveURL(a)
				out = append(out, at)
			}
		case !s.Ready:
			at.Setup = s.Setup
			out = append(out, at)
		default:
			a, err := e.host.AddApp(ctx, s.Kind, c.Org, cmp.Or(person, c.Machine), agent, cur.preferred())
			if err != nil {
				at.Failed = oneLine(err.Error(), 300)
			} else {
				at.Name, at.Made, at.InstallURL = cmp.Or(a.Name, cur.preferred()), true, approveURL(a)
			}
			out = append(out, at)
		}
	}
	sdk.WriteJSON(w, http.StatusOK, map[string]any{"name": cur.preferred(), "apps": out})
}

// approveURL is where a person approves an app that needs it, and empty for one that doesn't.
func approveURL(a sdk.App) string {
	if a.Installed && !a.Outdated {
		return ""
	}
	return a.InstallURL
}
