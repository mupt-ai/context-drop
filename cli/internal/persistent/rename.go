package persistent

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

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
	if err := e.host.CheckName(org, cur.id(org), next); err != nil {
		bad(w, "%s", err)
		return
	}
	if !allowed(next) {
		return
	}
	// Do not hold a lease while waiting for the person's approval. Recheck
	// after approval under the same lease used for app creation and rebinds.
	unlock, err := extensionapi.LockAgentNames(e.host, org)
	if err != nil {
		bad(w, "%s", err)
		return
	}
	defer unlock()
	if err := e.host.CheckName(org, cur.id(org), next); err != nil {
		bad(w, "%s", err)
		return
	}
	err = e.change(org, func(st *orgState) error {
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
	unlock()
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
		if err := e.host.SyncIdentity(r.Context(), org, cur.id(org)); err != nil {
			out["warning"] = err.Error()
		}
		extensionapi.WriteJSON(w, http.StatusOK, out)
	}
}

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
			var out struct{ Name, Warning string }
			if err := c.Post(cmd.Context(), "agents/rename", renameRequest{Name: args[0], NewName: args[1]}, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Renamed %s to %s. Message it at %s.\n", args[0], out.Name, Machine(out.Name))
			if out.Warning != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), out.Warning)
			}
			return nil
		},
	}
}

// AgentProfile resolves only an exact live instance, never a reusable alias.
func (e *Ext) AgentProfile(org, id string) (string, string, error) {
	machine, _, _ := pool.SplitID(id)
	p, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	if err != nil {
		return "", "", err
	}
	if p.id(org) != id {
		return "", "", errNoAgent
	}
	return p.preferred(), instance(p), nil
}
