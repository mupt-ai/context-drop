package hires

// Credentials are what hires think and work with, saved once and used by every agent made after:
// a person's subscriptions (see subscriptions.go) and their connection with Dari (see link.go), keys for model
// providers, and an E2B key for their computers. A person saves their own, and an owner the org's. An agent made with no key of its own takes
// what is saved: one of the org's the org's first and then its maker's, and a person's own agent only that
// person's. It holds no copy: it names whose it uses (hires.ModelFrom, E2BFrom), so a key saved again
// reaches every agent on it with its next message, and one taken away stops them, with why.
//
// A person's credentials are theirs for as long as they are in the org. Nobody else's agent is put on them,
// and nothing shows a key once it is saved.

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
	"contextdrop.dev/context-drop/internal/pool"
)

// CredsOrg is whose the org's own saved credentials are. A person's are theirs by their ID.
const CredsOrg = "org"

// credsItem is a person's own connection with Dari, as the console's connect flow names what is connected
// (extensionapi.ItemConnecter): never an agent's name, which starts with a letter or a digit.
const credsItem = "~credentials"

// KindE2B is the saved E2B key, among the kinds of saved credential: the others are dari-link, a person's
// connection with Dari, and each model provider's ID.
const KindE2B = "e2b"

// creds are the credentials one person, or the org, saved.
type creds struct {
	// Name is what the person is called, to say whose an agent's key is.
	Name string `json:"name,omitempty"`
	// Since is when the person joined the org, as the server has it: someone who left and joined again starts
	// with none.
	Since string `json:"since,omitempty"`
	// Link is the refresh token of the person's grant at Dari Link, sealed, and LinkStart a connection they
	// started and have not finished. LinkOn is what the grant is bound to, for one made at a gateway the
	// server's operator runs; without it the grant is one at Dari.
	Link      string     `json:"link,omitempty"`
	LinkOn    *linkBound `json:"link_on,omitempty"`
	LinkAt    time.Time  `json:"link_at,omitzero"`
	LinkStart *linkStart `json:"link_start,omitempty"`
	// Keys are model keys, by provider, and a person's subscriptions, by their kind where a provider would be.
	// SubStart is a sign-in to one that they started and have not finished.
	Keys     map[string]*savedKey `json:"keys,omitempty"`
	SubStart *subStart            `json:"sub_start,omitempty"`
	// E2B is an E2B key, sealed.
	E2B   string    `json:"e2b,omitempty"`
	E2BAt time.Time `json:"e2b_at,omitzero"`
}

// savedKey is a key for a model provider, sealed, with the model it was tried with: what an agent that names
// no other starts on. With Sub it is a person's subscription: what is sealed is what its provider gave them.
type savedKey struct {
	Model
	Sealed string    `json:"sealed"`
	At     time.Time `json:"at,omitzero"`
	Sub    *subInfo  `json:"sub,omitempty"`
}

func (c *creds) empty() bool {
	return c.Link == "" && c.LinkStart == nil && len(c.Keys) == 0 && c.SubStart == nil && c.E2B == ""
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
// since had saved goes as it does, and their connections with Dari are ended.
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
	// ended are the credentials that went with whoever left: their grants are ended at Dari, and the computers
	// of the agents on their E2B keys thrown away, while there is a key to do it with.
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
			e.revokeSealedLink(cr.Link, cr.LinkOn)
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

// scopesFor is whose saved credentials an agent may be put on by who, the person making or changing it ("" for
// a machine no person added), in the order they are looked in: a person's own agent takes only that person's,
// and the org's takes the org's before those of whoever asks.
func scopesFor(c hire, who string) []string {
	switch {
	case c.Personal && who != "" && who == c.Owner:
		return []string{who}
	case c.Personal:
		return nil
	case who != "":
		return []string{CredsOrg, who}
	}
	return []string{CredsOrg}
}

// found is a saved credential an agent can think with: whose it is, and either their connection with Dari or
// a provider's key.
type found struct {
	whose string
	link  bool
	key   *savedKey
}

// pick finds what an agent thinks with among the credentials of scopes, in order: the provider's, or with none
// named, a subscription that is signed in, then a connection with Dari, then the key saved last.
func (e *Ext) pick(st orgState, org string, scopes []string, provider string) (found, bool, error) {
	// last is the one saved last among a person's subscriptions that still serve, or among keys.
	last := func(cr *creds, subs bool) *savedKey {
		var out *savedKey
		for _, id := range sortedKeys(cr.Keys) {
			k := cr.Keys[id]
			if (k.Sub != nil) == subs && (k.Sub == nil || (!k.Sub.Ended && len(k.Sub.Models) > 0)) && (out == nil || k.At.After(out.At)) {
				out = k
			}
		}
		return out
	}
	for _, whose := range scopes {
		cr, err := e.read(st, org, whose)
		if err != nil {
			return found{}, false, err
		}
		if cr == nil {
			continue
		}
		if provider == "" && whose != CredsOrg {
			if k := last(cr, true); k != nil {
				return found{whose: whose, key: k}, true, nil
			}
		}
		if _, usable := e.appOf(cr.LinkOn); usable && (provider == "" || provider == dariLink) && cr.Link != "" && whose != CredsOrg {
			return found{whose: whose, link: true}, true, nil
		}
		switch {
		case provider == dariLink:
		case provider != "":
			if k := cr.Keys[provider]; k != nil {
				return found{whose: whose, key: k}, true, nil
			}
		default:
			if k := last(cr, false); k != nil {
				return found{whose: whose, key: k}, true, nil
			}
		}
	}
	return found{}, false, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// pickE2B finds whose saved E2B key an agent's computer is on, among scopes in order.
func (e *Ext) pickE2B(st orgState, org string, scopes []string) (string, bool, error) {
	for _, whose := range scopes {
		cr, err := e.read(st, org, whose)
		if err != nil {
			return "", false, err
		}
		if cr != nil && cr.E2B != "" {
			return whose, true, nil
		}
	}
	return "", false, nil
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
	st, err := e.all(org)
	if err != nil {
		return "", err
	}
	cr, err := e.read(st, org, c.ModelFrom)
	if err != nil {
		return "", err
	}
	if cr == nil || cr.Keys[c.Provider] == nil || cr.Keys[c.Provider].Sub != nil {
		return "", fmt.Errorf("it thinks with %s saved %s key, which is gone: save one again with `cdrop hire credentials set --key KEY`, or give it a key of its own with `cdrop hire edit %s --key KEY`", whose(st, c.ModelFrom), c.Provider, c.preferred())
	}
	return e.host.Unseal(cr.Keys[c.Provider].Sealed)
}

// savedE2B is the saved E2B key a hire's computer is on.
func (e *Ext) savedE2B(org string, c hire) (string, error) {
	st, err := e.all(org)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errUnread, err)
	}
	cr, err := e.read(st, org, c.E2BFrom)
	if err != nil {
		return "", err
	}
	if cr == nil || cr.E2B == "" {
		return "", fmt.Errorf("its computer is on %s saved E2B key, which is gone: save one again with `cdrop hire credentials set --e2b-key KEY`, or give it a key of its own with `cdrop hire edit %s --e2b-key KEY`", whose(st, c.E2BFrom), c.preferred())
	}
	return e.host.Unseal(cr.E2B)
}

// hasKey reports whether the agent has what it thinks with, of its own or saved: a key, or for one on Dari
// Link a connection.
func (e *Ext) hasKey(st orgState, org string, c hire) bool {
	if c.ModelFrom == "" {
		return c.KeySealed != ""
	}
	cr := e.saved(st, org, c.ModelFrom)
	switch {
	case cr == nil:
		return false
	case c.Provider == dariLink:
		return cr.Link != ""
	}
	return cr.Keys[c.Provider] != nil
}

// SavedItem is one saved credential, as it is shown: never the key.
type SavedItem struct {
	// Kind is dari-link for a connection with Dari, e2b for an E2B key, a model provider's ID for its key, with
	// the model a new agent starts on and, for an endpoint or a Dari router, where it is, or for a person's
	// subscription (Subscription), its kind, with what it is called and whose account it is there.
	Kind         string `json:"kind"`
	Subscription bool   `json:"subscription,omitempty"`
	Name         string `json:"name,omitempty"`
	Account      string `json:"account,omitempty"`

	Model   string    `json:"model,omitempty"`
	BaseURL string    `json:"base_url,omitempty"`
	At      time.Time `json:"at,omitzero"`
	// UsedBy are the agents on it, by name.
	UsedBy []string `json:"used_by"`
	// Models are what a connection with Dari serves now, where that was asked for, or a subscription's, and
	// Reconnect why only connecting again would serve it (see linkGrant.reconnect): for a subscription,
	// "sign_in" once its provider ended the sign-in.
	Models    []LinkChoice `json:"models,omitempty"`
	Reconnect string       `json:"reconnect,omitempty"`
	// Failed is why Dari could not be asked.
	Failed string `json:"failed,omitempty"`
	// Manage is where the person changes what a connection shares, and ends it.
	Manage string `json:"manage,omitempty"`
}

// Credentials are what `cdrop hire credentials` shows: what the org saved, and what whoever asks did.
type Credentials struct {
	// Dari is whether a person can connect their plans here: the server has an app at Dari, or at a gateway
	// of its operator's.
	Dari bool `json:"dari"`
	// Gateway is whether they connect at a gateway of the operator's, which takes one ChatGPT plan.
	Gateway bool `json:"gateway,omitempty"`
	// Subscriptions are the kinds of subscription a person signs in to here, which the server then keeps.
	Subscriptions []SubKind `json:"subscriptions,omitempty"`
	// Mine are the asker's own, nil for a machine no person added. Name is what they are called.
	Mine *[]SavedItem `json:"mine,omitempty"`
	Name string       `json:"name,omitempty"`
	Org  []SavedItem  `json:"org"`
	// CanOrg is whether whoever asks may change the org's from where they ask: an owner, in the console.
	CanOrg bool `json:"can_org"`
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
			if (model && a.ModelFrom == id && a.Provider == kind) || (!model && a.E2BFrom == id) {
				names = append(names, a.preferred())
			}
		}
		slices.Sort(names)
		return names
	}
	if cr.Link != "" {
		out = append(out, SavedItem{Kind: dariLink, At: cr.LinkAt, UsedBy: used(true, dariLink), Manage: manageURL(cr.LinkOn)})
	}
	for _, p := range sortedKeys(cr.Keys) {
		k := cr.Keys[p]
		if k.Sub != nil {
			out = append(out, subItem(p, k, used(true, p)))
			continue
		}
		out = append(out, SavedItem{Kind: p, Model: k.Model.Model, BaseURL: k.BaseURL, At: k.At, UsedBy: used(true, p)})
	}
	if cr.E2B != "" {
		out = append(out, SavedItem{Kind: KindE2B, At: cr.E2BAt, UsedBy: used(false, "")})
	}
	return out
}

// credentials are the org's saved credentials and who's own, with what their connection with Dari serves now
// where models is set, which asks Dari.
func (e *Ext) credentials(ctx context.Context, org, who, name string, models bool) (Credentials, error) {
	st, err := e.all(org)
	if err != nil {
		return Credentials{}, err
	}
	out := Credentials{Dari: e.connects(), Gateway: e.connectApp().own, Org: e.items(st, org, CredsOrg), Name: name}
	if who == "" {
		return out, nil
	}
	out.Subscriptions = e.subKinds(ctx)
	mine := e.items(st, org, who)
	for i := range mine {
		if mine[i].Kind != dariLink || !models {
			continue
		}
		g, err := e.linkRefresh(ctx, org, hire{Model: Model{Provider: dariLink}, ModelFrom: who})
		if err != nil {
			mine[i].Failed = err.Error()
			continue
		}
		mine[i].Models, mine[i].Reconnect = g.choices(""), g.reconnect()
	}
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
func (e *Ext) save(w http.ResponseWriter, r *http.Request, org, id, name string, in SaveCredentials) bool {
	key, e2b := strings.TrimSpace(in.Key), strings.TrimSpace(in.E2BKey)
	if key == "" && e2b == "" {
		bad(w, "give a key to save: one for a model, or an E2B key for agents' computers")
		return false
	}
	if e.off() {
		noWorker(w)
		return false
	}
	var k *savedKey
	if key != "" {
		model, err := in.Model.complete(key)
		if err != nil {
			bad(w, "%v", err)
			return false
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
		if err := e.check(r.Context(), model, key); err != nil {
			extensionapi.WriteError(w, http.StatusBadGateway, "model", fmt.Sprintf("%s did not answer as %s: %v", model.Provider, model.Model, err))
			return false
		}
		sealed, err := e.host.Seal(key)
		if err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return false
		}
		k = &savedKey{Model: model, Sealed: sealed, At: time.Now().UTC()}
	}
	sealedE2B := ""
	if e2b != "" {
		if !e.computerKeyWorks(w, r, Settings{E2BKey: e2b}) {
			return false
		}
		var err error
		if sealedE2B, err = e.host.Seal(e2b); err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return false
		}
	}
	// had is the E2B key this one takes the place of.
	had := ""
	err := e.changeCreds(org, id, name, func(cr *creds) error {
		had = ""
		if k != nil {
			if cr.Keys == nil {
				cr.Keys = map[string]*savedKey{}
			}
			cr.Keys[k.Provider] = k
		}
		if sealedE2B != "" {
			had, cr.E2B, cr.E2BAt = cr.E2B, sealedE2B, time.Now().UTC()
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
func credsChanged(w http.ResponseWriter, err error) bool {
	switch {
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

// unsave takes one of whose saved credentials away, by kind. A connection with Dari is ended at Dari, and the
// computers of the agents on an E2B key are thrown away while there is a key to do it with. Agents on what
// went get no answer until they are given another, and their pages say why.
func (e *Ext) unsave(org, id, kind string) error {
	kind = strings.TrimSpace(kind)
	ended, e2b := "", ""
	var endedOn *linkBound
	err := e.changeCreds(org, id, "", func(cr *creds) error {
		ended, e2b, endedOn = "", "", nil
		switch {
		case kind == dariLink && cr.Link != "":
			// It is gone from here first, so nothing is served with it whatever its gateway then says.
			ended, endedOn, cr.Link, cr.LinkOn, cr.LinkAt = cr.Link, cr.LinkOn, "", nil, time.Time{}
			// A connection they started before and have not finished does not bring it back.
			cr.LinkStart = nil
		case kind == KindE2B && cr.E2B != "":
			e2b, cr.E2B, cr.E2BAt = cr.E2B, "", time.Time{}
		case cr.Keys[kind] != nil:
			delete(cr.Keys, kind)
			// A sign-in to it that they started and have not finished does not bring it back.
			if cr.SubStart != nil && cr.SubStart.Provider == kind {
				cr.SubStart = nil
			}
		default:
			return errNoCredential
		}
		return nil
	})
	if err == nil {
		e.revokeSealedLink(ended, endedOn)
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
	var in struct {
		Models bool `json:"models"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	user, person := e.host.Person(c.Org, c.Machine)
	out, err := e.credentials(r.Context(), c.Org, user, person, in.Models)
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
	if !ok || !e.save(w, r, c.Org, id, name, in) {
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
	if !ok || !credsChanged(w, e.unsave(c.Org, id, in.Kind)) {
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
	out, err := e.credentials(r.Context(), org, user, person, false)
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
	out, err := e.credentials(r.Context(), c.Org, c.UserID, c.Name, r.URL.Query().Has("models"))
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
	var in SaveCredentials
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	id, ok := webCreds(w, c, in.Org)
	if !ok || !e.save(w, r, c.Org, id, c.Name, in) {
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
	if !ok || !credsChanged(w, e.unsave(c.Org, id, r.PathValue("kind"))) {
		return
	}
	e.webCredsAnswer(w, r, c, id, "removed")
}

// connectCreds is where a person approves their own connection with Dari, which every agent they put on it
// thinks with. agent, where one is named, is put on it once it is made.
func (e *Ext) connectCreds(c extensionapi.WebCaller, agent, state string) (string, error) {
	app := e.connectApp()
	if !app.on() {
		return "", pool.Errorf("unsupported", "this server has no Dari Link app, so its hires can't use Dari Link")
	}
	if c.UserID == "" {
		return "", pool.Errorf("forbidden", "sign in as a person to connect with Dari")
	}
	verifier, challenge, err := pkce()
	if err != nil {
		return "", err
	}
	sealed, err := e.host.Seal(verifier)
	if err != nil {
		return "", err
	}
	start := &linkStart{State: stateHash(state), Verifier: sealed, By: c.UserID, Until: time.Now().Add(linkTTL), Agent: agent}
	if app.own {
		// Nobody is sent to a gateway that does not say it is set up for this server.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := e.ownCheck(ctx, app)
		cancel()
		if err != nil {
			return "", pool.Errorf("unsupported", "%v", err)
		}
		on := e.bound(app, "")
		start.On = &on
	}
	err = e.changeCreds(c.Org, c.UserID, c.Name, func(cr *creds) error { cr.LinkStart = start; return nil })
	if errors.Is(err, errNotMember) {
		return "", pool.Errorf("forbidden", "%v", err)
	} else if err != nil {
		return "", err
	}
	return e.authorizeURL(app, state, challenge), nil
}

// finishCreds trades Dari's code for the person's grant, which is theirs from then on: the one they had is
// ended, and every agent on their connection thinks with this one. agent, where the connection was started
// for one, is put on it.
func (e *Ext) finishCreds(r *http.Request, c extensionapi.WebCaller, agent, state, code string) string {
	// The start is marked as taken first, so the same state finishes nothing twice. It stays where it is while
	// Dari is asked: a connection removed meanwhile takes it away, and the grant is then not theirs.
	var start *linkStart
	err := e.changeCreds(c.Org, c.UserID, "", func(cr *creds) error {
		s := cr.LinkStart
		if s == nil || s.Taken || s.By != c.UserID || s.Agent != agent || !s.is(state) {
			return errNoChange
		}
		taken := *s
		taken.Taken = true
		start, cr.LinkStart = s, &taken
		return nil
	})
	if err != nil || start == nil {
		return extensionapi.ItemExpired
	}
	// mine reports whether the start taken is still the one in their credentials.
	mine := func(cr *creds) bool {
		return cr != nil && cr.LinkStart != nil && cr.LinkStart.Taken && cr.LinkStart.State == start.State
	}
	log := e.host.Log().With("org", c.Org, "person", c.UserID, "agent", agent)
	// dropped is nothing having come of it: the start is done with.
	dropped := func() {
		_ = e.changeCreds(c.Org, c.UserID, "", func(cr *creds) error {
			if !mine(cr) {
				return errNoChange
			}
			cr.LinkStart = nil
			return nil
		})
	}
	// It is finished with the app it was started with, which is the one people connect with now and as it
	// was then: the code goes nowhere else, and no connection is made where none is started any more.
	app := e.connectApp()
	if !app.on() || app.own != (start.On != nil) || (app.own && *start.On != e.bound(app, "")) {
		dropped()
		return extensionapi.ItemExpired
	}
	g, sealed, refused := e.linkTrade(r.Context(), app, start, code, log)
	if refused != "" {
		dropped()
		return refused
	}
	var binding *linkBound
	if app.own {
		// What is saved is bound to the gateway, the app, the callback and the one plan approved.
		p, _ := g.ownPlan("")
		b := e.bound(app, p.ID)
		binding = &b
	}
	var was hire
	old, connected, kept := "", false, false
	var oldOn *linkBound
	_, since, member, _ := e.host.Member(c.Org, c.UserID)
	err = e.change(c.Org, func(st *orgState) error {
		was, old, oldOn, connected, kept = hire{}, "", nil, false, false
		cr := st.Creds[c.UserID]
		if !member || (cr != nil && cr.Since != since) {
			return errNotMember
		}
		// They removed their connection, or started another, while Dari was asked: this one is not kept.
		if !mine(cr) {
			return errNoChange
		}
		var p *hire
		if agent != "" {
			// It is put on the connection only while whoever connected may still change it.
			if p = st.Agents[agent]; p == nil || !mayEdit(c, *p) {
				return errNoAgent
			}
		}
		cr.LinkStart = nil
		if p != nil {
			// Whether it was connected before, on a grant of its own or on a person's connection.
			was = *p
			on := st.Creds[was.ModelFrom]
			connected = was.Provider == dariLink && (was.KeySealed != "" || (on != nil && on.Link != ""))
		}
		old, oldOn = cr.Link, cr.LinkOn
		cr.Link, cr.LinkOn, cr.LinkAt, cr.Name = sealed, binding, time.Now().UTC(), firstOf(c.Name, cr.Name)
		if p != nil {
			p.Model = Model{Provider: dariLink, Model: g.firstModel(p.Model, connected)}
			p.KeySealed, p.ModelFrom = "", c.UserID
			// Why its last message failed was before this connection.
			p.Failed = ""
		}
		kept = true
		return nil
	})
	if err != nil || !kept {
		e.revokeLink(app, g.RefreshToken)
		if errors.Is(err, errNotMember) {
			return extensionapi.ItemForbidden
		}
		dropped()
		return extensionapi.ItemExpired
	}
	// The grant they had before, and one the agent had to itself, are done with.
	e.revokeSealedLink(old, oldOn)
	e.revokeSealed(was)
	e.forget(c.Org)
	e.wake()
	what := "Saved credentials"
	if agent != "" {
		what = "Hire " + was.preferred()
	}
	e.host.Connection(r, c.Org, firstOf(c.Name, c.UserID), what, dariLink, true)
	log.Info("a person connected with Dari Link")
	return ""
}

// linkedAgents are the names of the org's agents on a person's connection with Dari.
func linkedAgents(st orgState, id string) []string {
	var out []string
	for name, a := range st.Agents {
		if a.Provider == dariLink && a.ModelFrom == id {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}
