package hires

import (
	"context"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/extensions/sdk"
)

// SavedItem is one saved credential, as it is shown: never the key.
type SavedItem struct {
	// Kind is e2b for an E2B key, a model provider's ID for its key, with
	// an optional endpoint, or for a person's
	// subscription (Subscription), its kind, with what it is called and whose account it is there.
	// ID is the stable slot, equal to Kind for the original provider slot.
	ID         string `json:"id"`
	CanReplace bool   `json:"can_replace"`
	keyMetadata
	Kind         string `json:"kind"`
	Subscription bool   `json:"subscription,omitempty"`
	Name         string `json:"name,omitempty"`
	Account      string `json:"account,omitempty"`

	Model   string    `json:"model,omitempty"`
	BaseURL string    `json:"base_url,omitempty"`
	At      time.Time `json:"at,omitzero"`
	// UsedBy are the agents on it, by name.
	UsedBy []string `json:"used_by"`
	// Models are what a subscription serves, and Reconnect why only signing in again would serve it: "sign_in"
	// once its provider ended the sign-in.
	Models    []SubModel `json:"models,omitempty"`
	Reconnect string     `json:"reconnect,omitempty"`
}

// Credentials are what `cdrop hire credentials` shows: what the org saved, and what whoever asks did.
type Credentials struct {
	// Subscriptions are the kinds of subscription a person signs in to here, which the server then keeps.
	Subscriptions []SubKind `json:"subscriptions,omitempty"`
	// Mine are the asker's own, nil for a machine no person added. Name is what they are called.
	Mine *[]SavedItem `json:"mine,omitempty"`
	Name string       `json:"name,omitempty"`
	Org  []SavedItem  `json:"org"`
	// CanOrg is whether whoever asks may change the org's from where they ask: an owner, in the console.
	CanOrg          bool `json:"can_org"`
	CustomEndpoints bool `json:"custom_endpoints"`
	CanValidate     bool `json:"can_validate"`
}

// items lists whose saved credentials.
func (e *Ext) items(st orgState, org, id string) []SavedItem {
	out := []SavedItem{}
	cr := e.saved(st, org, id)
	if cr == nil {
		return out
	}
	used := func(model bool, kind string) []string {
		names := []string{}
		for _, a := range st.Agents {
			if (model && a.ModelFrom == id && a.slot() == kind && a.BaseURL == cr.Keys[kind].BaseURL) || (!model && a.E2BFrom == id) {
				names = append(names, a.preferred())
			}
		}
		slices.Sort(names)
		return names
	}
	for _, p := range sortedKeys(cr.Keys) {
		k := cr.Keys[p]
		if k.Sub != nil {
			item := subItem(k.Provider, k, used(true, p))
			item.ID, item.keyMetadata = p, k.Meta
			out = append(out, item)
			continue
		}
		out = append(out, SavedItem{ID: p, Kind: k.Provider, keyMetadata: k.Meta, BaseURL: k.BaseURL, At: k.At, UsedBy: used(true, p), CanReplace: !e.off() && id == CredsOrg && allowedCredentialEndpoint(k.Model)})
	}
	if cr.E2B != "" {
		out = append(out, SavedItem{ID: KindE2B, Kind: KindE2B, keyMetadata: cr.E2BMeta, At: cr.E2BAt, UsedBy: used(false, ""), CanReplace: !e.off() && id == CredsOrg})
	}
	return out
}

// credentials are the org's saved credentials and who's own.
func (e *Ext) credentials(ctx context.Context, org, who, name string) (Credentials, error) {
	st, err := e.all(org)
	if err != nil {
		return Credentials{}, err
	}
	out := Credentials{Org: e.items(st, org, CredsOrg), Name: name, CustomEndpoints: len(credentialHosts()) > 0, CanValidate: !e.off()}
	if who == "" {
		return out, nil
	}
	out.Subscriptions = e.subKinds(ctx)
	mine := e.items(st, org, who)
	out.Mine = &mine
	return out, nil
}

// credsCaller is whose credentials a machine's call is about: the org's, once an owner approves what, or those of
// the person who added the machine. When it may not, it has answered.
func (e *Ext) credsCaller(w http.ResponseWriter, r *http.Request, c sdk.Caller, org bool, action, what string) (id, name string, ok bool) {
	if org {
		return CredsOrg, "", e.host.Approved(w, r, c, Name+".credentials."+action, what)
	}
	user, person := e.host.Person(c.Org, c.Machine)
	if user == "" {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "saved credentials are a person's, and this machine was added by nobody the org knows; sign in with `cdrop web`, or save the org's with --org")
		return "", "", false
	}
	return user, person, true
}

func (e *Ext) handleCredsList(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	if !sdk.MachinesOnly(w, c) {
		return
	}
	user, person := e.host.Person(c.Org, c.Machine)
	out, err := e.credentials(r.Context(), c.Org, user, person)
	if !succeeded(w, err) {
		return
	}
	sdk.WriteJSON(w, http.StatusOK, out)
}

func (e *Ext) handleCredsSet(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in SaveCredentials
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	what := binding("set", Settings{Name: "credentials", Key: in.Key, Model: in.Model, E2BKey: in.E2BKey})
	id, _, ok := e.credsCaller(w, r, c, in.Org, "set", what)
	if !ok {
		return
	}
	allowModelCheck(w)
	if succeeded(w, e.saveKeys(r.Context(), c.Org, in, credentialWrite{}, false)) {
		e.credsSaid(w, r, c.Org, id, c.Machine, "saved")
	}
}

func (e *Ext) handleCredsRemove(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in RemoveCredentials
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	id, _, ok := e.credsCaller(w, r, c, in.Org, "remove", "remove "+in.Kind)
	if ok && succeeded(w, e.unsave(c.Org, id, in.Kind, nil)) {
		e.credsSaid(w, r, c.Org, id, c.Machine, "removed")
	}
}

// credsSaid answers a change to saved credentials with what is saved now, and logs a change to the org's.
func (e *Ext) credsSaid(w http.ResponseWriter, r *http.Request, org, id, by, did string) {
	if id == CredsOrg {
		e.host.Changed(r, org, by, "the org's saved credentials ("+did+")")
	}
	e.host.Log().Info("hires: saved credentials changed", "org", org, "whose", id, "by", by, "did", did)
	// Beside the org's, whoever's machine asked sees their own, as the list shows them.
	user, person := e.host.Person(org, by)
	out, err := e.credentials(r.Context(), org, user, person)
	if !succeeded(w, err) {
		return
	}
	sdk.WriteJSON(w, http.StatusOK, out)
}

// webCreds is whose credentials a console call is about. When whoever asks may not change them, it has
// answered.
func webCreds(w http.ResponseWriter, c sdk.WebCaller, org bool) (id string, ok bool) {
	switch {
	case c.UserID == "":
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "sign in as a person to save credentials here, or save them with `cdrop hire credentials set`")
	case org && !c.Owner:
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "only an owner of "+c.Org+" changes the org's saved credentials")
	case org:
		return CredsOrg, true
	default:
		return c.UserID, true
	}
	return "", false
}

func (e *Ext) handleWebCreds(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	w.Header().Set("Cache-Control", "no-store")
	out, err := e.credentials(r.Context(), c.Org, c.UserID, c.Name)
	if !succeeded(w, err) {
		return
	}
	out.CanOrg = c.UserID != "" && c.Owner
	sdk.WriteJSON(w, http.StatusOK, out)
}

func (e *Ext) webCredsAnswer(w http.ResponseWriter, r *http.Request, c sdk.WebCaller, id, did string) {
	if id == CredsOrg {
		e.host.Changed(r, c.Org, c.Name, "the org's saved credentials ("+did+")")
	}
	e.host.Log().Info("hires: saved credentials changed in the console", "org", c.Org, "whose", id, "by", c.Name, "did", did)
	e.handleWebCreds(w, r, c)
}

// webCredsNamed is webCreds for a call that says whose in its path.
func webCredsNamed(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) (id string, ok bool) {
	whose := r.PathValue("whose")
	if whose != "mine" && whose != CredsOrg {
		sdk.WriteError(w, http.StatusNotFound, "not_found", "saved credentials are mine or org")
		return "", false
	}
	return webCreds(w, c, whose == CredsOrg)
}

func (e *Ext) handleWebSaveCreds(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	var in struct {
		SaveCredentials
		credentialWrite
	}
	if !sdk.Decode(w, r, &in) {
		return
	}
	id, ok := webCreds(w, c, in.Org)
	if !ok || !succeeded(w, in.credentialWrite.check()) {
		return
	}
	allowModelCheck(w)
	if succeeded(w, e.saveKeys(r.Context(), c.Org, in.SaveCredentials, in.credentialWrite, true)) {
		e.webCredsAnswer(w, r, c, id, "saved")
	}
}

func (e *Ext) handleWebRemoveCreds(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	id, ok := webCredsNamed(w, r, c)
	if !ok {
		return
	}
	var expected *time.Time
	if raw := r.URL.Query().Get("at"); raw != "" {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			bad(w, "invalid credential version")
			return
		}
		expected = &at
	}
	if succeeded(w, e.unsave(c.Org, id, r.PathValue("kind"), expected)) {
		e.webCredsAnswer(w, r, c, id, "removed")
	}
}

func (e *Ext) handleWebRenameCredential(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	slot := r.PathValue("kind")
	id, ok := webCredsNamed(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Label    string     `json:"label"`
		At       *time.Time `json:"at"`
		ModelIDs *[]string  `json:"model_ids,omitempty"`
	}
	if !sdk.Decode(w, r, &in) {
		return
	}
	label, ok := credentialLabel(in.Label)
	if !ok || in.At == nil {
		bad(w, "enter a name of up to 80 characters and the credential version")
		return
	}
	var models []string
	var err error
	if in.ModelIDs != nil {
		models, err = credentialModelIDs(*in.ModelIDs)
	}
	if !succeeded(w, err) {
		return
	}
	err = e.changeCreds(c.Org, id, "", func(cr *creds) error {
		at, exists := credentialAt(cr, slot)
		if !exists || !at.Equal(*in.At) {
			return errCredentialChanged
		}
		if in.ModelIDs != nil {
			key := cr.Keys[slot]
			if id != CredsOrg || key == nil || key.Provider != custom {
				return errCredentialModels
			}
			key.Meta.ModelIDs = models
		}
		if slot == KindE2B {
			cr.E2BMeta.Label = label
		} else {
			cr.Keys[slot].Meta.Label = label
		}
		return nil
	})
	if succeeded(w, err) {
		e.webCredsAnswer(w, r, c, id, "renamed")
	}
}
