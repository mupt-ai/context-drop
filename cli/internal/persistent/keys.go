package persistent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/clikit"
)

// An API key lets one app message one persistent agent (see api.go). It is made and revoked by whoever changes
// the persistent agent: its person, or for the org's, a machine with an owner's approval. Its secret is shown
// once, when it is made; the server keeps only a hash of it. The same people, the same way, trust a key with the
// agent's tools, or take that back: when it is made, or later, and only ever for that one key.

// KeyInfo is an API key as it is listed: never its secret.
type KeyInfo struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	By    string    `json:"by,omitempty"`
	At    time.Time `json:"at"`
	// Tools is whether its app's messages have the agent's tools, not message_app alone, and ToolsBy who chose it.
	Tools   bool   `json:"tools"`
	ToolsBy string `json:"tools_by,omitempty"`
	// Key is the key itself, only in the answer to making it.
	Key string `json:"key,omitempty"`
}

var keyLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,39}$`)

func keyInfo(k apiKey) KeyInfo {
	return KeyInfo{ID: k.ID, Label: k.Label, By: k.By, At: k.At, Tools: k.Tools, ToolsBy: k.ToolsBy}
}

// keyTarget is the persistent agent a key call names; when there is none, it has answered.
func (e *Ext) keyTarget(w http.ResponseWriter, c extensionapi.Caller, name string) (persistent, bool) {
	cur, err := e.get(c.Org, name)
	switch {
	case errors.Is(err, errNoAgent):
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no persistent agent named %s (`cdrop agent list`)", name))
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	}
	return cur, err == nil
}

// mayKey admits making or revoking a key of cur's: from its person for one of their own, and with an owner's
// approval of what for the org's. tools is a change that gives a key the agent's tools, or takes them back,
// which an owner is asked for as that, never as a plain key.
func (e *Ext) mayKey(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, cur persistent, what string, tools bool) bool {
	if cur.Personal {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != cur.Owner {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's persistent agent; only they make and revoke its API keys, from a machine they added", cur.Name, firstOf(cur.OwnerName, "someone else")))
			return false
		}
		return true
	}
	action := Name + ".key"
	if tools {
		action = Name + ".key.tools"
	}
	return e.host.Approved(w, r, c, action, what)
}

func (e *Ext) handleKeyCreate(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name  string `json:"name"`
		Label string `json:"label"`
		Tools bool   `json:"tools"`
	}
	if !extensionapi.Decode(w, r, &in) {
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
	// An owner approving a key sees whether it gets the agent's tools.
	ask := map[string]any{"create": cur.Name, "label": in.Label}
	if in.Tools {
		ask["tools"] = true
	}
	what, _ := json.Marshal(ask)
	if !e.mayKey(w, r, c, cur, string(what), in.Tools) {
		return
	}
	_, person := e.host.Person(c.Org, c.Machine)
	e.makeKey(w, r, c.Org, cur, in.Label, in.Tools, firstOf(person, c.Machine))
}

// makeKey makes cur an API key labelled label, trusted with its tools or not, for by, and answers with it: the
// one time its secret is shown.
func (e *Ext) makeKey(w http.ResponseWriter, r *http.Request, org string, cur persistent, label string, tools bool, by string) {
	secret := newSecret()
	k := apiKey{ID: newID(), Label: label, Hash: keyHash(secret), By: by, At: time.Now().UTC()}
	if tools {
		k.Tools, k.ToolsBy = true, by
	}
	full, taken := false, false
	err := e.update(org, cur.Name, func(p *persistent) error {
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
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no persistent agent named %s", cur.Name))
		return
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	case full:
		bad(w, "%s has %d API keys, the most it may have; revoke one first", cur.Name, maxKeys)
		return
	case taken:
		bad(w, "%s has an API key labelled %s already", cur.Name, k.Label)
		return
	}
	e.forget(org)
	made := "made API key"
	if k.Tools {
		made = "made API key, trusted with its tools,"
	}
	e.host.Changed(r, org, by, fmt.Sprintf("persistent agent %s: %s %s (%s)", cur.Name, made, k.Label, k.ID))
	out := keyInfo(k)
	out.Key = keyPrefix + k.ID + "_" + secret
	// The one answer that has the secret is kept nowhere on the way.
	w.Header().Set("Cache-Control", "no-store")
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

func (e *Ext) handleKeyList(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	cur, ok := e.keyTarget(w, c, in.Name)
	if !ok {
		return
	}
	if cur.Personal {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != cur.Owner {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's persistent agent; only they see its API keys", cur.Name, firstOf(cur.OwnerName, "someone else")))
			return
		}
	}
	out := []KeyInfo{}
	for _, k := range cur.APIKeys {
		out = append(out, keyInfo(k))
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"keys": out})
}

func (e *Ext) handleKeyRevoke(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	cur, ok := e.keyTarget(w, c, in.Name)
	if !ok {
		return
	}
	// Whether a personal agent has a key is its person's to know.
	if cur.Personal {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != cur.Owner {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's persistent agent; only they make and revoke its API keys, from a machine they added", cur.Name, firstOf(cur.OwnerName, "someone else")))
			return
		}
	}
	k := cur.keyNamed(in.ID)
	if k == nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no API key %s (`cdrop agent key list %s`)", cur.Name, in.ID, cur.Name))
		return
	}
	what, _ := json.Marshal(map[string]any{"revoke": cur.Name, "id": k.ID})
	if !e.mayKey(w, r, c, cur, string(what), false) {
		return
	}
	_, person := e.host.Person(c.Org, c.Machine)
	e.revokeKey(w, r, c.Org, cur, *k, firstOf(person, c.Machine))
}

func (e *Ext) handleKeyTools(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name  string `json:"name"`
		ID    string `json:"id"`
		Tools *bool  `json:"tools"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if in.Tools == nil {
		bad(w, "say whether the key has the agent's tools: tools true or false")
		return
	}
	cur, ok := e.keyTarget(w, c, in.Name)
	if !ok {
		return
	}
	if cur.Personal {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != cur.Owner {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's persistent agent; only they make and revoke its API keys, from a machine they added", cur.Name, firstOf(cur.OwnerName, "someone else")))
			return
		}
	}
	k := cur.keyNamed(in.ID)
	if k == nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no API key %s (`cdrop agent key list %s`)", cur.Name, in.ID, cur.Name))
		return
	}
	what, _ := json.Marshal(map[string]any{"tools": cur.Name, "id": k.ID, "label": k.Label, "on": *in.Tools})
	if !e.mayKey(w, r, c, cur, string(what), true) {
		return
	}
	_, person := e.host.Person(c.Org, c.Machine)
	e.keyTools(w, r, c.Org, cur, *k, *in.Tools, firstOf(person, c.Machine))
}

// keyTools trusts k with cur's tools, or takes that back, for by. Taken back, a message of its app's in progress
// loses them at its next call (mayCallNow), and is stopped if it is using its computer (watchKey).
func (e *Ext) keyTools(w http.ResponseWriter, r *http.Request, org string, cur persistent, k apiKey, tools bool, by string) {
	var out KeyInfo
	same := false
	err := e.update(org, cur.Name, func(p *persistent) error {
		pk := p.key(k.ID)
		if pk == nil {
			return errNoAgent
		}
		if same = pk.Tools == tools; same {
			out = keyInfo(*pk)
			return errNoChange
		}
		pk.Tools, pk.ToolsBy = tools, ""
		if tools {
			pk.ToolsBy = by
		}
		out = keyInfo(*pk)
		return nil
	})
	switch {
	case errors.Is(err, errNoAgent):
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no API key %s", cur.Name, k.ID))
		return
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	case same:
		extensionapi.WriteJSON(w, http.StatusOK, out)
		return
	}
	e.forget(org)
	did := "took its tools from API key %s (%s)"
	if tools {
		did = "trusted API key %s (%s) with its tools"
	}
	e.host.Changed(r, org, by, fmt.Sprintf("persistent agent %s: "+did, cur.Name, k.Label, k.ID))
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// keyNamed is cur's API key with this ID, or else this label, or nil.
func (c persistent) keyNamed(idOrLabel string) *apiKey {
	if k := c.key(idOrLabel); k != nil {
		return k
	}
	for i := range c.APIKeys {
		if c.APIKeys[i].Label == idOrLabel {
			return &c.APIKeys[i]
		}
	}
	return nil
}

// revokeKey takes k from cur, for by, and deletes what its app was told: no other key reads it.
func (e *Ext) revokeKey(w http.ResponseWriter, r *http.Request, org string, cur persistent, k apiKey, by string) {
	err := e.update(org, cur.Name, func(p *persistent) error {
		p.APIKeys = slices.DeleteFunc(p.APIKeys, func(o apiKey) bool { return o.ID == k.ID })
		return nil
	})
	if err != nil && !errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.forget(org)
	e.dropAPI(org, cur.Name, k.ID)
	e.host.Changed(r, org, by, fmt.Sprintf("persistent agent %s: revoked API key %s (%s)", cur.Name, k.Label, k.ID))
	extensionapi.WriteJSON(w, http.StatusOK, map[string]string{"revoked": k.ID})
}

// The console makes and revokes an agent's keys as it changes the agent: whoever it belongs to, with nothing
// to approve, and only they see them.

func (e *Ext) handleWebKeys(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	out := []KeyInfo{}
	for _, k := range cur.APIKeys {
		out = append(out, keyInfo(k))
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"keys": out, "endpoint": strings.TrimRight(e.host.PublicURL(), "/") + "/v1/" + c.Org + "/agents/" + cur.Name + "/api"})
}

func (e *Ext) handleWebMakeKey(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	var in struct {
		Label string `json:"label"`
		Tools bool   `json:"tools"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	in.Label = strings.TrimSpace(in.Label)
	if !keyLabel.MatchString(in.Label) {
		bad(w, "a key's label is up to 40 letters, digits, spaces, and . _ -, like billing-app")
		return
	}
	e.makeKey(w, r, c.Org, cur, in.Label, in.Tools, c.Name)
}

func (e *Ext) handleWebKeyTools(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	var in struct {
		Tools *bool `json:"tools"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if in.Tools == nil {
		bad(w, "say whether the key has the agent's tools: tools true or false")
		return
	}
	k := cur.key(r.PathValue("id"))
	if k == nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no API key %s", cur.Name, r.PathValue("id")))
		return
	}
	e.keyTools(w, r, c.Org, cur, *k, *in.Tools, c.Name)
}

func (e *Ext) handleWebRevokeKey(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	k := cur.key(r.PathValue("id"))
	if k == nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no API key %s", cur.Name, r.PathValue("id")))
		return
	}
	e.revokeKey(w, r, c.Org, cur, *k, c.Name)
}

// keyCommand is `cdrop agent key`.
func keyCommand(env clikit.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key",
		Short: "Make, list, and revoke the API keys apps message a persistent agent with",
		Long: "An API key lets one app message one persistent agent over the API and read its answers (see the docs' Agent API page).\n" +
			"While the agent answers an app, message_app, which answers that app, is its only tool, unless you trust the key with\n" +
			"the agent's tools (--tools, or `key tools`): then its app asks the agent for work as you would, as a client of your own.\n" +
			"Its conversation is one memory, shared by everyone who messages it: give a key only to an app you would trust with what\n" +
			"the agent knows. A key is shown once; keep it on a server, never in a browser or an app people download.",
	}
	var label string
	var tools bool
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
			if k.Tools {
				fmt.Fprintf(cmd.ErrOrStderr(), "Its app's messages have %s's tools: whoever holds it can have %s do anything you gave it.\n", args[0], args[0])
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Apps send to %s/v1/%s/agents/%s/api/messages\n", strings.TrimRight(m.Server, "/"), m.Org, args[0])
			fmt.Fprintln(cmd.OutOrStdout(), k.Key)
			return nil
		},
	}
	create.Flags().StringVar(&label, "label", "", "what the app is called, like billing-app (required)")
	create.Flags().BoolVar(&tools, "tools", false, "trust the key with the agent's tools, for a client of your own: its app can have the agent do anything you gave it")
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
				trusted := ""
				if k.Tools {
					trusted = "  has its tools"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  by %s, %s%s\n", k.ID, k.Label, firstOf(k.By, "?"), k.At.Local().Format("2006-01-02"), trusted)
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
	toolsCmd := &cobra.Command{
		Use:   "tools NAME KEY on|off",
		Short: "Trust an API key, by its ID or label, with the agent's tools, or take that back",
		Long: "With on, the key's app asks the agent for work as you would: its messages have every tool the agent was given, and\n" +
			"it answers with message_app. Give it only to a client of your own, such as a terminal app; whoever holds the key can have\n" +
			"the agent do anything you gave it. With off, its messages have message_app alone again, from the next call of one in\n" +
			"progress.",
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			on := args[2] == "on"
			if !on && args[2] != "off" {
				return fmt.Errorf("say on or off, not %q", args[2])
			}
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			if err := c.Post(cmd.Context(), "agents/keys/tools", map[string]any{"name": args[0], "id": args[1], "tools": on}, nil); err != nil {
				return err
			}
			if on {
				fmt.Fprintf(cmd.ErrOrStderr(), "API key %s of persistent agent %s has its tools.\n", args[1], args[0])
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "API key %s of persistent agent %s answers with message_app alone.\n", args[1], args[0])
			}
			return nil
		},
	}
	cmd.AddCommand(create, list, revoke, toolsCmd)
	return cmd
}
