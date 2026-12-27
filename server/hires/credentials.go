package hires

// A saved credential is referenced, never copied. A person saves only subscriptions; an API key someone saved of their
// own before that is still listed, for them to remove, and serves nothing.

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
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

// savedKey seals a provider key with the endpoint it is for. Only a subscription's names a model: the one a hire
// that names none starts on.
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
var errNotMember = refusal{http.StatusForbidden, "forbidden", "only someone in the org saves credentials of their own"}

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
// key whose has saved now reaches too is kept: that is the key saved as this runs, which another save may have put
// there since the one this follows.
//
// The save it follows stands whether it works or not: the old key is gone from here, so there is nothing to try
// again with. A computer it missed is one E2B has paused or pauses once idle, in an account its owner still has the
// key to.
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
		if a := st.Agents[name]; a.E2BFrom == whose && a.Sandbox {
			e.killComputer(org, *a, key, now)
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

// errKeyGone is a hire on a saved key that is no longer one it may use, as someone's own once was.
var errKeyGone = errors.New("this saved API key is no longer available to this hire; give it a key of its own")

// savedKey is the org's saved key a hire thinks with.
func (e *Ext) savedKey(org string, c hire) (string, error) {
	if !c.OrgKeys || c.ModelFrom != CredsOrg {
		return "", errKeyGone
	}
	st, err := e.all(org)
	if err != nil {
		return "", err
	}
	var k *savedKey
	if cr := st.Creds[CredsOrg]; cr != nil {
		k = cr.Keys[c.slot()]
	}
	switch {
	case k == nil && c.Credential != "":
		return "", fmt.Errorf("its saved %s key, which is gone, must be replaced by selecting another credential on this hire", c.Provider)
	case k == nil:
		return "", fmt.Errorf("it thinks with the org's saved %s key, which is gone: save one again with `cdrop hire credentials set --org --key KEY`, or give it a key of its own with `cdrop hire edit %s --key KEY`", c.Provider, c.preferred())
	case k.Provider != c.Provider || k.BaseURL != c.BaseURL:
		return "", errors.New("the saved key is for a different endpoint; select the endpoint again on this hire")
	}
	return e.host.Unseal(k.Sealed)
}

// savedE2B is the org's saved E2B key a hire's computer is on.
func (e *Ext) savedE2B(org string, c hire) (string, error) {
	if !c.OrgKeys || c.E2BFrom != CredsOrg {
		return "", errKeyGone
	}
	st, err := e.all(org)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errUnread, err)
	}
	cr := st.Creds[CredsOrg]
	if cr == nil || cr.E2B == "" {
		return "", fmt.Errorf("its computer is on the org's saved E2B key, which is gone: save one again with `cdrop hire credentials set --org --e2b-key KEY`, or give it a key of its own with `cdrop hire edit %s --e2b-key KEY`", c.preferred())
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
	if cr == nil {
		return false
	}
	k := cr.Keys[c.slot()]
	return k != nil && c.matchesPlan(k) && k.Provider == c.Provider && k.BaseURL == c.BaseURL && (k.Sub != nil) == isSub(c.Provider)
}

// The console's calls do what `cdrop hire credentials` does: a person changes their own, an owner the org's.

// keyMetadata is what a saved key is listed with, taken when it is sealed, so it is never opened to list it.
type keyMetadata struct {
	ModelIDs    []string `json:"model_ids,omitempty"`
	Label       string   `json:"label,omitempty"`
	LastFour    string   `json:"last_four,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Unchecked   bool     `json:"unchecked,omitempty"`
}

func describeKey(key string) keyMetadata {
	// Don't disclose part of a short key. Provider keys are printable ASCII.
	if len(key) < 16 {
		return keyMetadata{}
	}
	meta := keyMetadata{Fingerprint: digest(key)}
	if end := key[len(key)-4:]; strings.IndexFunc(end, func(r rune) bool { return r < 33 || r > 126 }) == -1 {
		meta.LastFour = end
	}
	return meta
}

func credentialAt(cr *creds, slot string) (time.Time, bool) {
	if cr != nil {
		if slot == KindE2B {
			return cr.E2BAt, cr.E2B != ""
		}
		if k := cr.Keys[slot]; k != nil {
			return k.At, true
		}
	}
	return time.Time{}, false
}
