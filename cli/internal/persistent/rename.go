package persistent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/clikit"
	"contextdrop.dev/context-drop/internal/pool"
)

// Name is the immutable machine and storage key. Only user input goes through
// lookup: runners, grants, logs and full IDs must never follow a short alias.
func (p persistent) preferred() string {
	if len(p.Names) > 0 {
		return p.Names[0]
	}
	return p.Name
}

func (st orgState) named(name string) *persistent {
	if p := st.Agents[name]; p != nil {
		return p
	}
	for _, p := range st.Agents {
		if slices.Contains(p.Names, name) {
			return p
		}
	}
	return nil
}

func (e *Ext) lookup(org, name string) (persistent, error) {
	st, err := e.all(org)
	if err != nil {
		return persistent{}, err
	}
	if p := st.named(name); p != nil {
		return *p, nil
	}
	return persistent{}, errNoAgent
}

func validName(name string) bool {
	return persistentName.MatchString(name) && pool.ValidMachineName(Machine(name))
}

var errTaken = errors.New("that name already belongs to another persistent agent")

type renameRequest struct {
	Name    string `json:"name"`
	NewName string `json:"new_name"`
	Agent   string `json:"agent,omitempty"`
}

func (e *Ext) handleRename(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	var in renameRequest
	if !extensionapi.MachinesOnly(w, c) || !extensionapi.Decode(w, r, &in) {
		return
	}
	cur, err := e.lookup(c.Org, in.Name)
	if errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.rename(w, r, c.Org, c.Machine, cur, in, func(next string) bool {
		return e.allowChange(w, r, c, cur, "rename", cur.id(c.Org)+" "+cur.preferred()+" "+next)
	})
}

func (e *Ext) handleWebRename(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	var in renameRequest
	if !ok || !webMine(w, c, cur) || !extensionapi.Decode(w, r, &in) {
		return
	}
	in.Name = r.PathValue("name")
	e.rename(w, r, c.Org, c.Name, cur, in, func(string) bool { return true })
}

func (e *Ext) rename(w http.ResponseWriter, r *http.Request, org, by string, cur persistent, in renameRequest, allowed func(string) bool) {
	next := strings.TrimSpace(in.NewName)
	if !validName(next) {
		bad(w, "use up to 41 lowercase letters, digits and dashes, starting with a letter or digit")
		return
	}
	if in.Name != cur.preferred() || in.Agent != "" && in.Agent != cur.id(org) {
		extensionapi.WriteError(w, http.StatusConflict, "changed", "the agent changed; refresh and try again")
		return
	}
	if next == in.Name {
		bad(w, "choose a different name")
		return
	}
	if !allowed(next) {
		return
	}
	err := e.change(org, func(st *orgState) error {
		p := st.Agents[cur.Name]
		if p == nil || p.Session != cur.Session || p.preferred() != in.Name {
			return errNoAgent
		}
		if other := st.named(next); other != nil && other != p {
			return errTaken
		}
		delete(st.Retired, next)
		if len(p.Names) == 0 {
			p.Names = []string{p.Name}
		}
		p.Names = append([]string{next}, slices.DeleteFunc(p.Names, func(n string) bool { return n == next })...)
		return nil
	})
	switch {
	case errors.Is(err, errTaken):
		extensionapi.WriteError(w, http.StatusConflict, "exists", err.Error())
	case errors.Is(err, errNoAgent):
		extensionapi.WriteError(w, http.StatusConflict, "changed", "the agent changed; refresh and try again")
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	default:
		e.forget(org)
		e.host.Changed(r, org, by, "persistent agent "+in.Name+" renamed to "+next)
		out := map[string]string{"name": next, "agent": cur.id(org)}
		if apps := e.renameApps(r.Context(), org, cur); apps != nil {
			out["apps"] = oneLine(apps.Error(), 500)
		}
		extensionapi.WriteJSON(w, http.StatusOK, out)
	}
}

// renameAppsWait is the longest a rename waits on the agent's apps at its sources.
const renameAppsWait = 30 * time.Second

// renameApps gives the agent's own apps named for it, such as its Slack bot, the name it has now. The agent
// is renamed whatever comes of it: the error says which apps keep their old name, and why. Renames take
// turns, and each reads the agent's names again in its turn, so the last leaves its apps on its latest
// name whichever rename got there first.
func (e *Ext) renameApps(ctx context.Context, org string, cur persistent) error {
	renamingApps.Lock()
	defer renamingApps.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renameAppsWait)
	defer cancel()
	now, err := e.get(org, cur.Name)
	if errors.Is(err, errNoAgent) || err == nil && (now.Session != cur.Session || instance(now) != instance(cur)) {
		return nil // removed, its apps with it
	}
	if err != nil {
		return err
	}
	to := now.preferred()
	from := slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(append([]string{now.Name}, now.Names...)))), func(n string) bool { return n == to })
	if err = e.host.RenameApps(ctx, org, now.id(org), from, to); err != nil {
		e.host.Log().Warn("persistent agent: its apps were not renamed", "org", org, "agent", now.Name, "to", to, "err", err)
	}
	return err
}

var renamingApps sync.Mutex

func renameCommand(env clikit.CLI) *cobra.Command {
	return &cobra.Command{
		Use:   "rename NAME NEW-NAME",
		Short: "Rename a persistent agent, keeping its old address working",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var out struct{ Name, Apps string }
			if err := c.Post(cmd.Context(), "agents/rename", renameRequest{Name: args[0], NewName: args[1]}, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Renamed %s to %s. Message it at %s.\n", args[0], out.Name, Machine(out.Name))
			if out.Apps != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s.\n", out.Apps)
			}
			return nil
		},
	}
}
