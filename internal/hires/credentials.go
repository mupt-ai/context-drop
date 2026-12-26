package hires

// A saved credential is referenced, never copied.
// Legacy personal keys stay private and removable, never candidates for selection.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// CredsOrg is whose the org's own saved credentials are. A person's are theirs by their ID.
const CredsOrg = "org"

// KindE2B is the saved E2B key, among the kinds of saved credential: the others are each model provider's ID,
// and each kind of subscription.
const KindE2B = "e2b"

// creds are the credentials one person, or the org, saved.
type creds struct {
	// Name is what the person is called, to say whose an agent's key is.
	Name string `json:"name,omitempty"`
	// Since is when the person joined the org, as the server has it: someone who left and joined again starts
	// with none.
	Since string `json:"since,omitempty"`
	// Keys are model keys, by provider, and a person's subscriptions, by their kind where a provider would be.
	// SubStart is a sign-in to one that they started and have not finished.
	Keys     map[string]*savedKey `json:"keys,omitempty"`
	SubStart *subStart            `json:"sub_start,omitempty"`
	// E2B is an E2B key, sealed.
	E2B     string      `json:"e2b,omitempty"`
	E2BMeta keyMetadata `json:"e2b_meta,omitzero"`
	E2BAt   time.Time   `json:"e2b_at,omitzero"`
}

// savedKey seals a provider key at its endpoint. Only subscriptions use the
// embedded model ID. Legacy API key model IDs are readable but ignored.
type savedKey struct {
	Model
	Sealed string      `json:"sealed"`
	At     time.Time   `json:"at,omitzero"`
	Meta   keyMetadata `json:"meta,omitzero"`
	Sub    *subInfo    `json:"sub,omitempty"`
}

func (c *creds) empty() bool {
	return len(c.Keys) == 0 && c.SubStart == nil && c.E2B == ""
}

// saved returns whose credentials: the org's, or a person's while they are in the org as they were when they
// saved them. Nil is none, and so is the store not answering: they are not known to be theirs still, so they
// serve nothing for now.
func (e *Ext) saved(st orgState, org, whose string) *creds {
	cr, _ := e.read(st, org, whose)
	return cr
}

// read is saved, with an error when it cannot be told whether the person is in the org still. What they saved
// is then neither there nor gone, and a hire is not made or changed as if it were gone.
func (e *Ext) read(st orgState, org, whose string) (*creds, error) {
	cr := st.Creds[whose]
	if cr == nil || whose == CredsOrg {
		return cr, nil
	}
	_, since, ok, err := e.host.Member(org, whose)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnread, err)
	}
	if !ok || since != cr.Since {
		return nil, nil
	}
	return cr, nil
}

// errUnread is saved credentials that could not be read: neither there nor gone, so nothing is decided as if
// they were gone.
var errUnread = errors.New("saved credentials could not be read, try again")

// errNotMember is someone who is not in the org having credentials saved.
var errNotMember = errors.New("only someone in the org saves credentials of their own")

// changeCreds changes whose saved credentials, the org's or a person's called name. What people who have left
// since had saved goes as it does.
func (e *Ext) changeCreds(org, whose, name string, fn func(*creds) error) error {
	since := ""
	if whose != CredsOrg {
		var ok bool
		var err error
		if _, since, ok, err = e.host.Member(org, whose); err != nil {
			return err
		} else if !ok {
			return errNotMember
		}
	}
	// Who has left is asked before the change: the host is not asked anything while the org's state is held.
	left := map[string]string{}
	if now, err := e.all(org); err == nil {
		for id, cr := range now.Creds {
			if id == CredsOrg || id == whose {
				continue
			}
			// Someone the store could not be asked about has not left: their credentials stay.
			if _, s, ok, err := e.host.Member(org, id); err == nil && (!ok || s != cr.Since) {
				left[id] = cr.Since
			}
		}
	}
	// ended are the credentials that went with whoever left: the computers of the agents on their E2B keys are
	// thrown away, while there is a key to do it with.
	ended := map[string]*creds{}
	err := e.change(org, func(st *orgState) error {
		clear(ended)
		for id, cr := range st.Creds {
			if id == CredsOrg {
				continue
			}
			was, gone := left[id]
			if (id == whose && cr.Since != since) || (gone && was == cr.Since) {
				ended[id] = cr
				delete(st.Creds, id)
			}
		}
		if st.Creds == nil {
			st.Creds = map[string]*creds{}
		}
		cr := st.Creds[whose]
		if cr == nil {
			cr = &creds{Since: since}
			st.Creds[whose] = cr
		}
		if name != "" {
			cr.Name = name
		}
		if err := fn(cr); err != nil {
			return err
		}
		if cr.empty() {
			delete(st.Creds, whose)
		}
		return nil
	})
	if err == nil {
		for id, cr := range ended {
			// Someone back in the org saving a key again has their agents on it: their computers are kept when
			// it is a key to the account they are in.
			e.dropComputers(org, id, cr.E2B)
		}
		e.forget(org)
	}
	return err
}

// dropComputers throws away the computers of the agents on whose saved E2B key, in the account of the key that
// was saved, sealed: it was replaced, or is gone, and nothing else could reach them after. A computer that the
// key whose has saved now reaches too is kept, as both are keys to one E2B account: that is the key saved as
// this runs, which another save may have put there since the one this follows. The worker does it, as it is
// the one that reaches E2B.
//
// It is tried once, as throwAway is for one hire's computer, and the save it follows stands whether it works
// or not: the old key is gone from here, so there is nothing to try again with. A computer it missed is one
// E2B has paused or pauses once idle, in an account its owner still has the key to.
func (e *Ext) dropComputers(org, whose, sealed string) {
	if sealed == "" {
		return
	}
	key, err := e.host.Unseal(sealed)
	st, err2 := e.all(org)
	now := ""
	if cr := st.Creds[whose]; err == nil && err2 == nil && cr != nil && cr.E2B != "" {
		now, err = e.host.Unseal(cr.E2B)
	}
	if err = errors.Join(err, err2); err != nil {
		e.host.Log().Warn("hires: computers on a saved E2B key were not thrown away", "org", org, "whose", whose, "err", err)
		return
	}
	if key == now {
		return
	}
	for _, name := range sortedKeys(st.Agents) {
		a := st.Agents[name]
		if a.E2BFrom != whose || !a.Sandbox {
			continue
		}
		in := map[string]string{"org": org, "agent": a.workerKey(), "key": key}
		if now != "" {
			in["unless"] = now
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := e.worker(ctx, "computer/kill", in, nil)
		cancel()
		if err != nil {
			e.host.Log().Warn("hire: its computer was not thrown away", "org", org, "agent", name, "err", err)
		}
	}
}

// A subscription must be named. Neither an omitted provider nor a generic
// saved-key request can spend a user's plan.
func (c hire) credentialSource(who, provider string) string {
	if isSub(provider) {
		if c.CreatorEdits && who == c.Owner && who != CredsOrg {
			return who
		}
		return ""
	}
	if c.OrgKeys {
		return CredsOrg
	}
	return ""
}

// pick selects a named credential or the most recent usable default in scope.
func (e *Ext) pick(st orgState, org, scope, provider string) (*savedKey, error) {
	if scope == "" {
		return nil, nil
	}
	cr, err := e.read(st, org, scope)
	if cr == nil || err != nil {
		return nil, err
	}
	var last *savedKey
	for _, id := range sortedKeys(cr.Keys) {
		k := cr.Keys[id]
		if (k.Sub != nil) != (scope != CredsOrg) {
			continue
		}
		if provider != "" {
			if id == provider {
				return k, nil
			}
			continue
		}
		if k.Sub != nil && (k.Sub.Ended || len(k.Sub.Models) == 0) {
			continue
		}
		if id == k.Provider && (last == nil || k.At.After(last.At)) {
			last = k
		}
	}
	return last, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// whose names whose saved credentials an agent is on, as people read it: "the org's", or "Ada's".
func whose(st orgState, id string) string {
	if id == CredsOrg {
		return "the org's"
	}
	if cr := st.Creds[id]; cr != nil && cr.Name != "" {
		return cr.Name + "'s"
	}
	return "its maker's"
}

// savedKey is the saved key a hire on someone's credentials thinks with.
func (e *Ext) savedKey(org string, c hire) (string, error) {
	if !c.OrgKeys || c.ModelFrom != CredsOrg {
		return "", errors.New("this saved API key is no longer available to this hire; give it a key of its own")
	}
	st, err := e.all(org)
	if err != nil {
		return "", err
	}
	cr, err := e.read(st, org, c.ModelFrom)
	if err != nil {
		return "", err
	}
	if cr == nil || cr.Keys[c.slot()] == nil || cr.Keys[c.slot()].Sub != nil {
		if c.Credential != "" {
			return "", fmt.Errorf("its saved %s key, which is gone, must be replaced by selecting another credential on this hire", c.Provider)
		}
		return "", fmt.Errorf("it thinks with %s saved %s key, which is gone: save one again with `cdrop hire credentials set --org --key KEY`, or give it a key of its own with `cdrop hire edit %s --key KEY`", whose(st, c.ModelFrom), c.Provider, c.preferred())
	}
	k := cr.Keys[c.slot()]
	if k.Provider != c.Provider || k.BaseURL != c.BaseURL {
		return "", errors.New("the saved key is for a different endpoint; select the endpoint again on this hire")
	}
	return e.host.Unseal(k.Sealed)
}

// savedE2B is the saved E2B key a hire's computer is on.
func (e *Ext) savedE2B(org string, c hire) (string, error) {
	if !c.OrgKeys || c.E2BFrom != CredsOrg {
		return "", errors.New("this saved API key is no longer available to this hire; give it a key of its own")
	}
	st, err := e.all(org)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errUnread, err)
	}
	cr, err := e.read(st, org, c.E2BFrom)
	if err != nil {
		return "", err
	}
	if cr == nil || cr.E2B == "" {
		return "", fmt.Errorf("its computer is on %s saved E2B key, which is gone: save one again with `cdrop hire credentials set --org --e2b-key KEY`, or give it a key of its own with `cdrop hire edit %s --e2b-key KEY`", whose(st, c.E2BFrom), c.preferred())
	}
	return e.host.Unseal(cr.E2B)
}

// authorizedSource checks stored billing, not what an editor may select.
func (c hire) authorizedSource() bool {
	if !c.CreatorEdits && isSub(c.Provider) {
		return c.ModelFrom != "" && c.ModelFrom != CredsOrg && !c.SharedPlanAt.IsZero()
	}
	return c.ModelFrom != "" && c.credentialSource(c.Owner, c.Provider) == c.ModelFrom
}

// hasKey reports whether the agent has what it thinks with, of its own or saved.
func (e *Ext) hasKey(st orgState, org string, c hire) bool {
	if c.ModelFrom == "" {
		return c.KeySealed != ""
	}
	if !c.authorizedSource() {
		return false
	}
	cr := e.saved(st, org, c.ModelFrom)
	return cr != nil && cr.Keys[c.slot()] != nil && c.matchesPlan(cr.Keys[c.slot()]) && cr.Keys[c.slot()].Provider == c.Provider && cr.Keys[c.slot()].BaseURL == c.BaseURL && (cr.Keys[c.slot()].Sub != nil) == isSub(c.Provider)
}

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

// SaveCredentials is a key to save: a model's, an E2B key, or both. Org saves it as the org's.
type SaveCredentials struct {
	Org bool   `json:"org,omitempty"`
	Key string `json:"key,omitempty"`
	Model
	E2BKey string `json:"e2b_key,omitempty"`
}

// RemoveCredentials names one saved credential to take away, by its kind.
type RemoveCredentials struct {
	Org  bool   `json:"org,omitempty"`
	Kind string `json:"kind"`
}

// save tries the keys given and saves them as whose. It reports whether it did; when not, it has answered.
func (e *Ext) save(w http.ResponseWriter, r *http.Request, org, id, name string, in SaveCredentials, op credentialWrite) bool {
	if !in.Org || id != CredsOrg {
		bad(w, "API keys can only be saved for the organization; use --org")
		return false
	}
	key, e2b := strings.TrimSpace(in.Key), strings.TrimSpace(in.E2BKey)
	if op.active() && (key == "") == (e2b == "") {
		bad(w, "add or replace one credential at a time")
		return false
	}
	if key == "" && e2b == "" {
		bad(w, "give a key to save: one for a model, or an E2B key for agents' computers")
		return false
	}
	if op.ModelIDs != nil && (e2b != "" || in.Provider != custom) {
		return credsChanged(w, errCredentialModels)
	}
	models, err := credentialModelIDs(op.ModelIDs)
	if err != nil {
		bad(w, "%s", err)
		return false
	}
	if e.off() {
		noWorker(w)
		return false
	}
	var k *savedKey
	slot := KindE2B
	if key != "" {
		// Older clients sent a model. It never determines a saved key's scope.
		dest, err := (Model{Provider: in.Provider, BaseURL: in.BaseURL}).providerEndpoint(key)
		if err != nil {
			bad(w, "%v", err)
			return false
		}
		slot = dest.Provider
		if op.ID != "" {
			slot = op.ID
		}
		// Validate scope, version, and destination before sending a key anywhere.
		st, err := e.all(org)
		if err != nil {
			return credsChanged(w, err)
		}
		cr := st.Creds[id]
		if op.Add {
			slot = newID()
		}
		if err := op.checkKey(cr, slot, dest); err != nil {
			return credsChanged(w, err)
		}
		if (op.Add || (op.ID != "" && dest.BaseURL != "")) && !allowedCredentialEndpoint(dest) {
			bad(w, "this endpoint is not enabled for new credentials on this server")
			return false
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
		var unchecked bool
		if op.active() {
			var result struct {
				Checked bool   `json:"checked"`
				Failed  string `json:"failed"`
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			err := e.worker(ctx, "credentials/check", map[string]any{"model": workerModel(dest), "key": key}, &result)
			cancel()
			if err != nil || result.Failed != "" {
				extensionapi.WriteError(w, http.StatusBadGateway, "model", "could not validate the API key; check the key and endpoint and try again")
				return false
			}
			unchecked = !result.Checked
		} else {
			// Keep the old CLI and inline checkout behavior with older workers.
			probe := dest
			probe.Model = defaultModels[dest.Provider]
			if err := e.check(r.Context(), probe, key); err != nil {
				extensionapi.WriteError(w, http.StatusBadGateway, "model", "could not validate the API key; check the key and endpoint and try again")
				return false
			}
		}
		sealed, err := e.host.Seal(key)
		if err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return false
		}
		k = &savedKey{Model: dest, Sealed: sealed, Meta: describeKey(key)}
		k.Meta.Unchecked = unchecked
	}
	sealedE2B := ""
	if e2b != "" {
		st, err := e.all(org)
		if err != nil {
			return credsChanged(w, err)
		}
		if !credsChanged(w, op.checkE2B(st.Creds[id])) {
			return false
		}
		if !e.validateSavedE2B(w, r, e2b) {
			return false
		}
		if sealedE2B, err = e.host.Seal(e2b); err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return false
		}
	}
	// had is the E2B key this one takes the place of.
	had := ""
	err = e.changeCreds(org, id, name, func(cr *creds) error {
		had = ""
		if k != nil {
			if cr.Keys == nil {
				cr.Keys = map[string]*savedKey{}
			}
			if err := op.checkKey(cr, slot, k.Model); err != nil {
				return err
			}
			if old := cr.Keys[slot]; old != nil {
				k.Meta.Label, k.Meta.ModelIDs = old.Meta.Label, old.Meta.ModelIDs
			}
			if op.Add {
				k.Meta.Label, k.Meta.ModelIDs = op.Label, models
			}
			k.At = time.Now().UTC()
			cr.Keys[slot] = k
		}
		if sealedE2B != "" {
			if err := op.checkE2B(cr); err != nil {
				return err
			}
			meta := describeKey(e2b)
			meta.Label = cr.E2BMeta.Label
			if op.Add {
				meta.Label = op.Label
			}
			had, cr.E2B, cr.E2BAt, cr.E2BMeta = cr.E2B, sealedE2B, time.Now().UTC(), meta
		}
		return nil
	})
	if !credsChanged(w, err) {
		return false
	}
	// A key to another E2B account moves the agents on it there: the computers they had are thrown away, as
	// when an agent's own key is changed.
	e.dropComputers(org, id, had)
	e.wake()
	return true
}

// credsChanged answers a change to saved credentials that failed, and reports whether it was made.
var errEndpointChange = errors.New("that key belongs to a different endpoint; remove it before saving another endpoint")

func credsChanged(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, errEndpointChange), errors.Is(err, errCredentialLimit), errors.Is(err, errCredentialModels):
		bad(w, "%s", err)
	case errors.Is(err, errCredentialChanged):
		extensionapi.WriteError(w, http.StatusConflict, "credential_changed", err.Error())
	case errors.Is(err, errNotMember):
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, errNoCredential):
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	}
	return err == nil
}

var errNoCredential = errors.New("nothing of that kind is saved")

// unsave takes one of whose saved credentials away, by kind. The computers of the agents on an E2B key are
// thrown away while there is a key to do it with. Agents on what
// went get no answer until they are given another, and their pages say why.
func (e *Ext) unsave(org, id, kind string, expected *time.Time) error {
	kind = strings.TrimSpace(kind)
	e2b := ""
	err := e.changeCreds(org, id, "", func(cr *creds) error {
		e2b = ""
		if expected != nil {
			at, exists := credentialAt(cr, kind)
			if !exists || !at.Equal(*expected) {
				return errCredentialChanged
			}
		}
		switch {
		case kind == KindE2B && cr.E2B != "":
			e2b, cr.E2B, cr.E2BAt, cr.E2BMeta = cr.E2B, "", time.Time{}, keyMetadata{}
		case cr.Keys[kind] != nil:
			delete(cr.Keys, kind)
			// A sign-in to it that they started and have not finished does not bring it back.
			if cr.SubStart != nil && cr.SubStart.slot() == kind {
				cr.SubStart = nil
			}
		default:
			return errNoCredential
		}
		return nil
	})
	if err == nil {
		e.dropComputers(org, id, e2b)
	}
	return err
}

// credsBinding is what an owner's approval of a change to the org's saved credentials is for, with keys as
// hashes.
func credsBinding(action string, in any) string {
	switch v := in.(type) {
	case SaveCredentials:
		v.Key, v.E2BKey = digest(v.Key), digest(v.E2BKey)
		return binding(action, Settings{Name: "credentials", Key: v.Key, Model: v.Model, E2BKey: v.E2BKey})
	case RemoveCredentials:
		return action + " " + v.Kind
	}
	return action
}

// credsCaller is whose credentials a machine's call is about: the org's, once an owner approves, or those of
// the person who added the machine. When it may not, it has answered.
func (e *Ext) credsCaller(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, org bool, action string, in any) (id, name string, ok bool) {
	if org {
		return CredsOrg, "", e.host.Approved(w, r, c, Name+".credentials."+action, credsBinding(action, in))
	}
	user, person := e.host.Person(c.Org, c.Machine)
	if user == "" {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "saved credentials are a person's, and this machine was added before the org knew people; sign in with `cdrop web`, or save the org's with --org")
		return "", "", false
	}
	return user, person, true
}

func (e *Ext) handleCredsList(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	user, person := e.host.Person(c.Org, c.Machine)
	out, err := e.credentials(r.Context(), c.Org, user, person)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

func (e *Ext) handleCredsSet(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in SaveCredentials
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	id, name, ok := e.credsCaller(w, r, c, in.Org, "set", in)
	if !ok || !e.save(w, r, c.Org, id, name, in, credentialWrite{}) {
		return
	}
	e.credsSaid(w, r, c.Org, id, c.Machine, "saved")
}

func (e *Ext) handleCredsRemove(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in RemoveCredentials
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	id, _, ok := e.credsCaller(w, r, c, in.Org, "remove", in)
	if !ok || !credsChanged(w, e.unsave(c.Org, id, in.Kind, nil)) {
		return
	}
	e.credsSaid(w, r, c.Org, id, c.Machine, "removed")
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
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// The console's calls do what `cdrop hire credentials` does: a person changes their own, an owner the org's.

// webCreds is whose credentials a console call is about. When whoever asks may not change them, it has
// answered.
func webCreds(w http.ResponseWriter, c extensionapi.WebCaller, org bool) (id string, ok bool) {
	switch {
	case c.UserID == "":
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "sign in as a person to save credentials here, or save them with `cdrop hire credentials set`")
	case org && !c.Owner:
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "only an owner of "+c.Org+" changes the org's saved credentials")
	case org:
		return CredsOrg, true
	default:
		return c.UserID, true
	}
	return "", false
}

func (e *Ext) handleWebCreds(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	w.Header().Set("Cache-Control", "no-store")
	out, err := e.credentials(r.Context(), c.Org, c.UserID, c.Name)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	out.CanOrg = c.UserID != "" && c.Owner
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

func (e *Ext) webCredsAnswer(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller, id, did string) {
	if id == CredsOrg {
		e.host.Changed(r, c.Org, c.Name, "the org's saved credentials ("+did+")")
	}
	e.host.Log().Info("hires: saved credentials changed in the console", "org", c.Org, "whose", id, "by", c.Name, "did", did)
	e.handleWebCreds(w, r, c)
}

func (e *Ext) handleWebSaveCreds(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	var in struct {
		SaveCredentials
		credentialWrite
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	id, ok := webCreds(w, c, in.Org)
	if !ok || !in.credentialWrite.valid(w) || !e.save(w, r, c.Org, id, c.Name, in.SaveCredentials, in.credentialWrite) {
		return
	}
	e.webCredsAnswer(w, r, c, id, "saved")
}

func (e *Ext) handleWebRemoveCreds(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	var scope string
	switch scope = r.PathValue("whose"); scope {
	case "mine", CredsOrg:
	default:
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", "saved credentials are mine or org")
		return
	}
	id, ok := webCreds(w, c, scope == CredsOrg)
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
	if !credsChanged(w, e.unsave(c.Org, id, r.PathValue("kind"), expected)) {
		return
	}
	e.webCredsAnswer(w, r, c, id, "removed")
}
