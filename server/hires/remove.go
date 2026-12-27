package hires

import (
	"context"
	"errors"
	"net/http"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// remove deletes a hire and all that was its: its runner stops, its apps (its Slack bot) are
// deleted, and its computer and conversation are thrown away. One made again under its name is a new agent.
// It reports whether there was one, and, apart, why an app it had is still there.
func (e *Ext) remove(ctx context.Context, org, name string) (removed bool, apps, err error) {
	var gone *hire
	err = e.change(org, func(st *orgState) error {
		if gone = st.Agents[name]; gone == nil {
			return errNoChange
		}
		for _, alias := range gone.Names {
			if alias == name {
				continue
			}
			if st.Retired == nil {
				st.Retired = map[string]string{}
			}
			st.Retired[alias] = gone.id(org)
		}
		delete(st.Agents, name)
		return nil
	})
	if err != nil || gone == nil {
		return false, nil, err
	}
	e.forget(org)
	e.dropPhoto(org, *gone)
	e.mu.Lock()
	run := e.runners[runnerKey(org, name)]
	delete(e.runners, runnerKey(org, name))
	e.mu.Unlock()
	if run != nil {
		run.stop()
	}
	e.unhost(org, name)
	e.forgetWorker(org, *gone)
	if gone.Sandbox {
		e.throwAway(org, *gone)
	}
	// Its keys went with it; what its apps were told goes too, revoked keys' included. One made again under
	// the name meanwhile keeps its own keys' conversations; when that can't be known, only this one's go.
	switch now, err := e.get(org, name); {
	case err == nil:
		e.dropAPIExcept(org, name, now.keyIDs())
	case errors.Is(err, errNoAgent):
		e.dropAPIExcept(org, name, nil)
	default:
		e.dropAPI(org, name, gone.keyIDs()...)
	}
	if apps = e.host.RemoveApps(ctx, org, gone.id(org)); apps != nil {
		e.host.Log().Warn("hire: its apps were not removed", "org", org, "agent", name, "err", apps)
	}
	err = e.forgetSession(org, *gone)
	e.wake()
	return true, apps, err
}

// unhost takes a hire that is gone off the org's agent list, unless it has been made again meanwhile.
func (e *Ext) unhost(org, name string) {
	var err error
	for try := 0; try < 3; try++ {
		if _, err = e.get(org, name); err == nil || errors.Is(err, errNoAgent) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	switch {
	case errors.Is(err, errNoAgent):
		e.host.Unhost(org, hireapi.Machine(name))
	case err != nil:
		e.host.Log().Warn("hire: a removed hire may still be listed", "org", org, "agent", name, "err", err)
	}
}

// throwAway kills a hire's computer, if it has made one, in the E2B account c had it in.
func (e *Ext) throwAway(org string, c hire) {
	key, err := e.e2bKey(org, c)
	if err != nil {
		e.host.Log().Warn("hire: its computer was not thrown away", "org", org, "agent", c.Name, "err", err)
		return
	}
	e.killComputer(org, c, key, "")
}

// killComputer kills the computer c has in the E2B account of key, unless the key unless reaches it too: both are
// then keys to one account. The worker does it, as it is the one that reaches E2B. It is tried once.
func (e *Ext) killComputer(org string, c hire, key, unless string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	in := map[string]string{"org": org, "agent": c.workerKey(), "key": key, "unless": unless}
	if err := e.worker(ctx, "computer/kill", in, nil); err != nil {
		e.host.Log().Warn("hire: its computer was not thrown away", "org", org, "agent", c.Name, "err", err)
	}
}

// Disconnect implements sdk.Disconnecter: an owner removes the org's hires in the console, and
// an org that is deleted takes its hires with it.
func (e *Ext) Disconnect(ctx context.Context, org string) (bool, error) {
	if !e.ready {
		return false, nil
	}
	st, err := e.all(org)
	if err != nil {
		return false, err
	}
	removed := false
	for name := range st.Agents {
		was, _, err := e.remove(ctx, org, name)
		if err != nil {
			return removed, err
		}
		removed = removed || was
	}
	return removed, nil
}

func (e *Ext) handleRemove(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in struct {
		Name string `json:"name"`
	}
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	cur, err := e.hireNamed(c.Org, in.Name)
	if !succeeded(w, err) || !e.allowChange(w, r, c, cur, "remove", binding("remove", hireapi.Settings{Name: in.Name})) {
		return
	}
	_, apps, err := e.remove(r.Context(), c.Org, cur.Name)
	if !succeeded(w, err) {
		return
	}
	e.host.Connection(r, c.Org, c.Machine, "Hire "+in.Name, "", false)
	sdk.WriteJSON(w, http.StatusOK, removedAnswer(cur.Name, apps))
}

// removedAnswer says a hire was removed and, when an app of its would not go, which is left: it
// is removed all the same.
func removedAnswer(name string, apps error) map[string]string {
	out := map[string]string{"removed": name}
	if apps != nil {
		out["apps"] = oneLine(apps.Error(), 200)
	}
	return out
}
