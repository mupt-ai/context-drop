package hires

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// An API key lets one app message one hire (see api.go). It is made and revoked by whoever changes
// the hire: its person, or for the org's, a machine with an owner's approval. Its secret is shown
// once, when it is made; the server keeps only a hash of it.

var keyLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,39}$`)

func keyInfo(k apiKey) hireapi.KeyInfo {
	return hireapi.KeyInfo{ID: k.ID, Label: k.Label, By: k.By, At: k.At}
}

func keyInfos(c hire) []hireapi.KeyInfo {
	out := []hireapi.KeyInfo{}
	for _, k := range c.APIKeys {
		out = append(out, keyInfo(k))
	}
	return out
}

func (e *Ext) handleKeyCreate(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in struct {
		Name  string `json:"name"`
		Label string `json:"label"`
	}
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	in.Label = strings.TrimSpace(in.Label)
	cur, err := e.hireNamed(c.Org, in.Name)
	if !succeeded(w, err) || !e.owns(w, c, cur) || !succeeded(w, cur.mayAddKey(in.Label)) {
		return
	}
	what, _ := json.Marshal(map[string]any{"create": cur.Name, "label": in.Label})
	if !e.allowChange(w, r, c, cur, "key", string(what)) {
		return
	}
	_, person := e.host.Person(c.Org, c.Machine)
	e.makeKey(w, r, c.Org, cur, in.Label, cmp.Or(person, c.Machine))
}

// mayAddKey refuses an API key labelled label that the hire may not have.
func (c hire) mayAddKey(label string) error {
	switch {
	case c.ModelFrom == senderPlan:
		return refuse(needConsent)
	case !keyLabel.MatchString(label):
		return refuse("a key's label is up to 40 letters, digits, spaces, and . _ -, like billing-app")
	case len(c.APIKeys) >= maxKeys:
		return refuse("%s has %d API keys, the most it may have; revoke one first", c.Name, maxKeys)
	case slices.ContainsFunc(c.APIKeys, func(k apiKey) bool { return k.Label == label }):
		return refuse("%s has an API key labelled %s already", c.Name, label)
	}
	return nil
}

// makeKey makes cur an API key labelled label, for by, and answers with it: the one time its secret is shown.
func (e *Ext) makeKey(w http.ResponseWriter, r *http.Request, org string, cur hire, label, by string) {
	secret := newSecret()
	k := apiKey{ID: newID(), Label: label, Hash: keyHash(secret), By: by, At: time.Now().UTC(), Tools: true}
	err := e.update(org, cur.Name, func(p *hire) error {
		if err := p.mayAddKey(label); err != nil {
			return err
		}
		p.APIKeys = append(p.APIKeys, k)
		return nil
	})
	if !succeeded(w, err) {
		return
	}
	e.forget(org)
	e.host.Changed(r, org, by, fmt.Sprintf("hire %s: made API key %s (%s)", cur.Name, k.Label, k.ID))
	out := keyInfo(k)
	out.Key = keyPrefix + k.ID + "_" + secret
	// The one answer that has the secret is kept nowhere on the way.
	w.Header().Set("Cache-Control", "no-store")
	sdk.WriteJSON(w, http.StatusOK, out)
}

func (e *Ext) handleKeyList(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in struct {
		Name string `json:"name"`
	}
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	cur, err := e.hireNamed(c.Org, in.Name)
	if !succeeded(w, err) || !e.owns(w, c, cur) {
		return
	}
	sdk.WriteJSON(w, http.StatusOK, map[string]any{"keys": keyInfos(cur)})
}

func (e *Ext) handleKeyRevoke(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	cur, err := e.hireNamed(c.Org, in.Name)
	if !succeeded(w, err) || !e.owns(w, c, cur) {
		return
	}
	k := cur.keyNamed(in.ID)
	if k == nil {
		sdk.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no API key %s (`cdrop hire key list %s`)", cur.Name, in.ID, cur.Name))
		return
	}
	what, _ := json.Marshal(map[string]any{"revoke": cur.Name, "id": k.ID})
	if !e.allowChange(w, r, c, cur, "key", string(what)) {
		return
	}
	_, person := e.host.Person(c.Org, c.Machine)
	e.revokeKey(w, r, c.Org, cur, *k, cmp.Or(person, c.Machine))
}

// keyNamed is cur's API key with this ID, or else this label, or nil.
func (c hire) keyNamed(idOrLabel string) *apiKey {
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
func (e *Ext) revokeKey(w http.ResponseWriter, r *http.Request, org string, cur hire, k apiKey, by string) {
	err := e.updateInbox(r.Context(), org, cur.Name, func(p *hire) error {
		if p.Session != cur.Session {
			return errNoAgent
		}
		p.APIKeys = slices.DeleteFunc(p.APIKeys, func(o apiKey) bool { return o.ID == k.ID })
		return nil
	})
	if !errors.Is(err, errNoAgent) && !succeeded(w, err) {
		return
	}
	e.forget(org)
	e.dropAPI(org, cur.Name, k.ID)
	e.host.Changed(r, org, by, fmt.Sprintf("hire %s: revoked API key %s (%s)", cur.Name, k.Label, k.ID))
	sdk.WriteJSON(w, http.StatusOK, map[string]string{"revoked": k.ID})
}

// The console makes and revokes an agent's keys as it changes the agent: whoever it belongs to, with nothing
// to approve, and only they see them.

func (e *Ext) handleWebKeys(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	sdk.WriteJSON(w, http.StatusOK, map[string]any{"keys": keyInfos(cur), "endpoint": strings.TrimRight(e.host.PublicURL(), "/") + "/v1/" + c.Org + "/agents/" + cur.Name + "/api"})
}

func (e *Ext) handleWebMakeKey(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	var in struct {
		Label string `json:"label"`
	}
	if !sdk.Decode(w, r, &in) {
		return
	}
	e.makeKey(w, r, c.Org, cur, strings.TrimSpace(in.Label), c.Name)
}

func (e *Ext) handleWebRevokeKey(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	k := cur.key(r.PathValue("id"))
	if k == nil {
		sdk.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no API key %s", cur.Name, r.PathValue("id")))
		return
	}
	e.revokeKey(w, r, c.Org, cur, *k, c.Name)
}
