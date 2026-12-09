package persistent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
)

// An API key lets one app message one persistent agent (see api.go). It is made and revoked by whoever changes
// the persistent agent: its person, or for the org's, a machine with an owner's approval. Its secret is shown
// once, when it is made; the server keeps only a hash of it.

// KeyInfo is an API key as it is listed: never its secret.
type KeyInfo struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	Tools []string  `json:"tools"`
	By    string    `json:"by,omitempty"`
	At    time.Time `json:"at"`
	// Key is the key itself, only in the answer to making it.
	Key string `json:"key,omitempty"`
}

var keyLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,39}$`)

func keyInfo(k apiKey) KeyInfo {
	return KeyInfo{ID: k.ID, Label: k.Label, Tools: append([]string{}, k.Tools...), By: k.By, At: k.At}
}

// keyTarget is the persistent agent a key call names; when there is none, it has answered.
func (e *Ext) keyTarget(w http.ResponseWriter, c extensions.Caller, name string) (persistent, bool) {
	cur, err := e.get(c.Org, name)
	switch {
	case errors.Is(err, errNoAgent):
		extensions.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no persistent agent named %s (`cdrop agent list`)", name))
	case err != nil:
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	}
	return cur, err == nil
}

// mayKey admits making or revoking a key of cur's: from its person for one of their own, and with an owner's
// approval of what for the org's.
func (e *Ext) mayKey(w http.ResponseWriter, r *http.Request, c extensions.Caller, cur persistent, what string) bool {
	if cur.Personal {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != cur.Owner {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's persistent agent; only they make and revoke its API keys, from a machine they added", cur.Name, firstOf(cur.OwnerName, "someone else")))
			return false
		}
		return true
	}
	return e.host.Approved(w, r, c, Name+".key", what)
}

func (e *Ext) handleKeyCreate(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name  string   `json:"name"`
		Label string   `json:"label"`
		Tools []string `json:"tools"`
	}
	if !extensions.Decode(w, r, &in) {
		return
	}
	in.Label = strings.TrimSpace(in.Label)
	if !keyLabel.MatchString(in.Label) {
		bad(w, "a key's label is up to 40 letters, digits, spaces, and . _ -, like billing-app")
		return
	}
	cur, ok := e.keyTarget(w, c, in.Name)
	if !ok {
		return
	}
	tools := []string{}
	for _, t := range in.Tools {
		t = strings.TrimSpace(t)
		switch {
		case t == "" || slices.Contains(tools, t):
		case t == appTool:
		case !slices.Contains(Tools, t):
			bad(w, "%s is not a tool; the tools are %s", t, strings.Join(Tools, ", "))
			return
		case !cur.has(t):
			bad(w, "%s was not given %s, so no key of its can give it", cur.Name, t)
			return
		default:
			tools = append(tools, t)
		}
	}
	sort.Strings(tools)
	what, _ := json.Marshal(map[string]any{"create": cur.Name, "label": in.Label, "tools": tools})
	if !e.mayKey(w, r, c, cur, string(what)) {
		return
	}
	_, person := e.host.Person(c.Org, c.Machine)
	secret := newSecret()
	k := apiKey{ID: newID(), Label: in.Label, Hash: keyHash(secret), Tools: tools, By: firstOf(person, c.Machine), At: time.Now().UTC()}
	full, taken := false, false
	err := e.update(c.Org, cur.Name, func(p *persistent) error {
		if full = len(p.APIKeys) >= maxKeys; full {
			return errNoChange
		}
		if taken = slices.ContainsFunc(p.APIKeys, func(o apiKey) bool { return o.Label == k.Label }); taken {
			return errNoChange
		}
		p.APIKeys = append(p.APIKeys, k)
		return nil
	})
	switch {
	case errors.Is(err, errNoAgent):
		extensions.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no persistent agent named %s", cur.Name))
		return
	case err != nil:
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	case full:
		bad(w, "%s has %d API keys, the most it may have; revoke one first", cur.Name, maxKeys)
		return
	case taken:
		bad(w, "%s has an API key labelled %s already", cur.Name, k.Label)
		return
	}
	e.forget(c.Org)
	e.host.Changed(r, c.Org, firstOf(person, c.Machine), fmt.Sprintf("persistent agent %s: made API key %s (%s)", cur.Name, k.Label, k.ID))
	out := keyInfo(k)
	out.Key = keyPrefix + k.ID + "_" + secret
	extensions.WriteJSON(w, http.StatusOK, out)
}

func (e *Ext) handleKeyList(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !extensions.Decode(w, r, &in) {
		return
	}
	cur, ok := e.keyTarget(w, c, in.Name)
	if !ok {
		return
	}
	if cur.Personal {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != cur.Owner {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's persistent agent; only they see its API keys", cur.Name, firstOf(cur.OwnerName, "someone else")))
			return
		}
	}
	out := []KeyInfo{}
	for _, k := range cur.APIKeys {
		out = append(out, keyInfo(k))
	}
	extensions.WriteJSON(w, http.StatusOK, map[string]any{"keys": out})
}

func (e *Ext) handleKeyRevoke(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}
	if !extensions.Decode(w, r, &in) {
		return
	}
	cur, ok := e.keyTarget(w, c, in.Name)
	if !ok {
		return
	}
	k := cur.key(in.ID)
	if k == nil {
		// A key may be named by its label too.
		for i := range cur.APIKeys {
			if cur.APIKeys[i].Label == in.ID {
				k = &cur.APIKeys[i]
			}
		}
	}
	if k == nil {
		extensions.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no API key %s (`cdrop agent key list %s`)", cur.Name, in.ID, cur.Name))
		return
	}
	id, label := k.ID, k.Label
	what, _ := json.Marshal(map[string]any{"revoke": cur.Name, "id": id})
	if !e.mayKey(w, r, c, cur, string(what)) {
		return
	}
	err := e.update(c.Org, cur.Name, func(p *persistent) error {
		p.APIKeys = slices.DeleteFunc(p.APIKeys, func(o apiKey) bool { return o.ID == id })
		return nil
	})
	if err != nil && !errors.Is(err, errNoAgent) {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.forget(c.Org)
	// What the agent said in its conversations goes with the key: no other key reads them.
	e.dropAPI(c.Org, cur.Name, id)
	_, person := e.host.Person(c.Org, c.Machine)
	e.host.Changed(r, c.Org, firstOf(person, c.Machine), fmt.Sprintf("persistent agent %s: revoked API key %s (%s)", cur.Name, label, id))
	extensions.WriteJSON(w, http.StatusOK, map[string]string{"revoked": id})
}

// keyCommand is `cdrop agent key`.
func keyCommand(env extensions.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key",
		Short: "Make, list, and revoke the API keys apps message a persistent agent with",
		Long: "An API key lets one app message one persistent agent over the API and read its answers (see the docs' Agent API page).\n" +
			"While the agent answers an app it has only message_app and the tools the key was given (--tools; none by default).\n" +
			"Its conversation is one memory, shared by everyone who messages it: give a key only to an app you would trust with what\n" +
			"the agent knows. A key is shown once; keep it on a server, never in a browser or an app people download.",
	}
	var label string
	var tools []string
	create := &cobra.Command{
		Use:   "create NAME --label LABEL",
		Short: "Make an API key for a persistent agent, and print it once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var k KeyInfo
			if err := c.Post(cmd.Context(), "agents/keys/create", map[string]any{"name": args[0], "label": label, "tools": tools}, &k); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Made API key %s (%s) for persistent agent %s. It is shown this once; keep it on a server.\n", k.Label, k.ID, args[0])
			fmt.Fprintf(cmd.ErrOrStderr(), "Apps send to %s/v1/%s/agents/%s/api/messages\n", strings.TrimRight(m.Server, "/"), m.Org, args[0])
			fmt.Fprintln(cmd.OutOrStdout(), k.Key)
			return nil
		},
	}
	create.Flags().StringVar(&label, "label", "", "what the app is called, like billing-app (required)")
	create.Flags().StringSliceVar(&tools, "tools", nil, "tools of the agent's it may use while it answers this app, beside message_app (default: none)")
	_ = create.MarkFlagRequired("label")
	var asJSON bool
	list := &cobra.Command{
		Use:   "list NAME",
		Short: "List a persistent agent's API keys",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var res struct {
				Keys []KeyInfo `json:"keys"`
			}
			if err := c.Post(cmd.Context(), "agents/keys/list", map[string]any{"name": args[0]}, &res); err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(res.Keys)
			}
			if len(res.Keys) == 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s has no API keys (`cdrop agent key create %s --label APP`).\n", args[0], args[0])
				return nil
			}
			for _, k := range res.Keys {
				tools := "message_app only"
				if len(k.Tools) > 0 {
					tools = "message_app, " + strings.Join(k.Tools, ", ")
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  %s  by %s, %s\n", k.ID, k.Label, tools, firstOf(k.By, "?"), k.At.Local().Format("2006-01-02"))
			}
			return nil
		},
	}
	list.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	revoke := &cobra.Command{
		Use:   "revoke NAME KEY",
		Short: "Revoke an API key, by its ID or label: it stops working at once, and its conversations are deleted",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			if err := c.Post(cmd.Context(), "agents/keys/revoke", map[string]any{"name": args[0], "id": args[1]}, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Revoked API key %s of persistent agent %s.\n", args[1], args[0])
			return nil
		},
	}
	cmd.AddCommand(create, list, revoke)
	return cmd
}
