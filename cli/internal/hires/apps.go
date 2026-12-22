package hires

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/clikit"
)

// appRequest is `hire app`: give a hire an app of its own where people message it, or take its apps away.
type appRequest struct {
	Name string `json:"name"`
	// On names one place the org's people message agents, by its extension's name; empty is every one.
	On     string `json:"on,omitempty"`
	Remove bool   `json:"remove,omitempty"`
}

// HireApp is one place people message a hire, as `hire app` leaves it: the app the hire has there, if any.
type HireApp struct {
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
	// Name is the app's, empty where the hire has none. Made and Removed say what this call did to it.
	Name    string `json:"name,omitempty"`
	Made    bool   `json:"made,omitempty"`
	Removed bool   `json:"removed,omitempty"`
	// InstallURL is where a person approves an app that is not installed, or lacks what it now asks for.
	InstallURL string `json:"install_url,omitempty"`
	// Setup is the command that lets the org make apps here, where it can't yet, and Failed why this place
	// did not do what was asked.
	Setup  string `json:"setup,omitempty"`
	Failed string `json:"failed,omitempty"`
}

// handleApp gives a hire an app of its own at each place it has none and the org can make one, as `create`
// does for a new hire, and says where the ones it has are approved. Asked to remove, it deletes them. Only
// making or deleting one is a change to the hire: a link to approve one it already has is given for the asking.
func (e *Ext) handleApp(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	var in appRequest
	if !extensionapi.MachinesOnly(w, c) || !extensionapi.Decode(w, r, &in) {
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
	if cur.Provider == prepaid {
		bad(w, "prepaid hires only accept console messages")
		return
	}
	if cur.ModelFrom == senderPlan {
		bad(w, needConsent)
		return
	}
	ctx, agent := r.Context(), cur.id(c.Org)
	sources := e.host.Sources(ctx, c.Org, agent)
	if in.On = strings.TrimSpace(in.On); in.On != "" {
		sources = slices.DeleteFunc(sources, func(s extensionapi.AgentSource) bool {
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
	changes := slices.ContainsFunc(sources, func(s extensionapi.AgentSource) bool {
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
	out := []HireApp{}
	for _, s := range sources {
		at := HireApp{Kind: s.Kind, Title: firstOf(s.Title, s.Kind)}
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
			a, err := e.host.AddApp(ctx, s.Kind, c.Org, firstOf(person, c.Machine), agent, cur.preferred())
			if err != nil {
				at.Failed = oneLine(err.Error(), 300)
			} else {
				at.Name, at.Made, at.InstallURL = firstOf(a.Name, cur.preferred()), true, approveURL(a)
			}
			out = append(out, at)
		}
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"name": cur.preferred(), "apps": out})
}

// approveURL is where a person approves an app that needs it, and empty for one that doesn't.
func approveURL(a extensionapi.App) string {
	if a.Installed && !a.Outdated {
		return ""
	}
	return a.InstallURL
}

func appCommand(env clikit.CLI) *cobra.Command {
	var on string
	var remove, noOpen bool
	cmd := &cobra.Command{
		Use:   "app NAME",
		Short: "Give a hire its own app where people message it, or approve the one it has",
		Long: "Gives a hire an app of its own, named for it, in each place the org's people message agents: there it is a bot\n" +
			"they mention, message and invite like a teammate. `create` makes one where it can, so this is for a hire that\n" +
			"has none, and for an app nobody approved yet or that asks to be approved again: it prints the link and opens it.\n\n" +
			"--remove deletes its apps. --on names one place, by its extension's name, when the org has several.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var out struct {
				Name string
				Apps []HireApp
			}
			if err := c.Post(cmd.Context(), "agents/app", appRequest{Name: args[0], On: on, Remove: remove}, &out); err != nil {
				return err
			}
			name, said := firstOf(out.Name, args[0]), false
			for _, a := range out.Apps {
				said = true
				switch {
				case a.Failed != "":
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s.\n", a.Title, a.Failed)
				case a.Removed:
					fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from %s.\n", a.Name, a.Title)
				case a.Name == "" && a.Setup != "":
					fmt.Fprintf(cmd.ErrOrStderr(), "%s can't make %s an app yet: run `%s` first.\n", a.Title, name, a.Setup)
				case a.Name == "":
					fmt.Fprintf(cmd.ErrOrStderr(), "%s can't make %s an app.\n", a.Title, name)
				case a.InstallURL == "":
					fmt.Fprintf(cmd.OutOrStdout(), "%s is installed on %s.\n", a.Name, a.Title)
				case a.Made:
					fmt.Fprintf(cmd.OutOrStdout(), "Made %s on %s.\n", a.Name, a.Title)
				}
			}
			if !said {
				fmt.Fprintf(cmd.OutOrStdout(), "%s has no app to remove.\n", name)
			}
			var pending []StatusApp
			for _, a := range out.Apps {
				pending = append(pending, StatusApp{Kind: a.Kind, Title: a.Title, Name: a.Name, InstallURL: a.InstallURL})
			}
			showPendingApps(cmd, pending, !noOpen)
			return nil
		},
	}
	cmd.Flags().StringVar(&on, "on", "", "only the place named, by its extension's name")
	cmd.Flags().BoolVar(&remove, "remove", false, "delete its apps instead")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print app approval links without opening them in a browser")
	return cmd
}
