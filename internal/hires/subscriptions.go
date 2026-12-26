package hires

// A subscription is a plan a person already pays for, such as ChatGPT, which their hires think with in place
// of an API key. The person signs in with the provider: the console, or `cdrop hire credentials connect`, shows
// a link and a code to type there. What the provider gives back is kept here, sealed, as one of that person's
// saved credentials (credentials.go), under the provider's ID where a key's provider would be. No other service
// keeps it: Dari's SDK, which the hires' worker loads (hires-worker/src/subscriptions.ts), signs the person in,
// renews what the provider gave, and serves a message with it, and holds nothing in between.
//
// A subscription is only ever a person's, never the org's. They have one of each kind: signing in again takes
// the place of the one before, for every hire on it. Before a message, a sign-in close to running out is
// renewed, one at a time for each person and kind, and the new one is kept before it is used, as a provider may
// end the one it replaced. A provider that says the sign-in is over leaves it marked ended, and the hires on it
// say to sign in again. Taking a subscription away deletes what is kept here; the provider is not told, so the
// person ends the sign-in there too if they want it gone everywhere.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// subWorker is the provider the worker serves a subscription's model as: the key that goes with it is what the
// subscription's own provider gave.
const subWorker = "subscription"

// subCode is how a subscription a hire can use is signed in to: a code the person types at the provider.
const subCode = "device_code"

// subStartTTL is the longest a sign-in is waited for, whatever the provider says.
const subStartTTL = 30 * time.Minute

// subPlans are the kinds of plan a hire can think with, as Dari's SDK names them: those that serve any app's
// requests, as a hire's are. A Claude plan serves only its own program's.
var subPlans = map[string]string{
	"openai_codex": "ChatGPT", "xai_grok": "Grok", "opencode_go": "OpenCode Go",
}

// isSub reports whether a provider is a kind of subscription, and not one a key is for.
func isSub(provider string) bool { return subPlans[provider] != "" }

// untaken reports whether a hire was saved on a provider this server does not take, as one made when it took
// others was. Such a hire answers nothing and says so, and stays as it is until it is given another model.
func untaken(provider string) bool {
	_, keyed := defaultModels[provider]
	return provider != "" && !keyed && !isSub(provider)
}

// refusedSettle is how long a renewal refused as ended waits for another server that may have just renewed the
// same sign-in to keep the new one.
const refusedSettle = time.Second

// SubModel is a model a subscription serves, as it is listed.
type SubModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// shortModel is a model's ID without its provider: gpt-5.5 for openai/gpt-5.5.
func shortModel(id string) string {
	return id[strings.LastIndex(id, "/")+1:]
}

// SubKind is a kind of subscription a person can connect here.
type SubKind struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Usage bool   `json:"usage,omitempty"`
}

// subInfo is what is known of a subscription that is kept, beside what the provider gave, which is sealed.
type subInfo struct {
	// Name is what the provider's plan is called, such as ChatGPT, and Account whose it is there.
	Name    string `json:"name"`
	Account string `json:"account,omitempty"`
	// Expires is when what the provider gave runs out, unless it is renewed first.
	Expires time.Time `json:"expires"`
	// Models are the models it serves, as a hire names them.
	Models []string `json:"models"`
	// Ended is set once the provider says the sign-in is over: only signing in again serves it.
	Ended bool `json:"ended,omitempty"`
}

// subStart is a sign-in a person started and has not finished: the half of it the provider is asked with,
// sealed. The other half, the link and the code, went to the person and is not kept.
type subStart struct {
	// ID tells one sign-in from the next: the state changes as the provider is asked.
	ID       string    `json:"id"`
	Provider string    `json:"provider"`
	State    string    `json:"state"`
	Slot     string    `json:"slot,omitempty"`
	Label    string    `json:"label,omitempty"`
	Until    time.Time `json:"until"`
}

func (s subStart) slot() string { return firstOf(s.Slot, s.Provider) }

// SubConnect is what a person is shown to sign in: where to go and the code to type there. Interval is how
// many seconds to leave between asking whether they have.
type SubConnect struct {
	Attempt  string    `json:"attempt"`
	Kind     string    `json:"kind"`
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	Code     string    `json:"code"`
	Interval int       `json:"interval"`
	Expires  time.Time `json:"expires"`
}

// SubFinished is how a sign-in stands: "pending" until the person approves, asked again after RetryAfter
// seconds, and then "connected", as Account.
type SubFinished struct {
	Status     string `json:"status"`
	RetryAfter int    `json:"retry_after,omitempty"`
	Name       string `json:"name,omitempty"`
	Account    string `json:"account,omitempty"`
}

// subGiven is what the provider gave for a subscription, as far as the server reads it. The rest is the SDK's.
type subGiven struct {
	Provider     string `json:"provider"`
	ExpiresAt    string `json:"expiresAt"`
	AccountEmail string `json:"accountEmail"`
}

// subKinds are the kinds of subscription a person can connect on this server: those its worker signs people in
// to with a code, of the kinds that serve any app's requests. None on a server with no worker, or one whose
// worker was built without Dari's SDK. The worker is asked at most once a minute.
func (e *Ext) subKinds(ctx context.Context) []SubKind {
	if e.off() {
		return nil
	}
	e.subMu.Lock()
	defer e.subMu.Unlock()
	if time.Now().Before(e.subUntil) {
		return e.subs
	}
	var out struct {
		Providers []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Authorization string `json:"authorization"`
			Usage         bool   `json:"usage"`
		} `json:"providers"`
	}
	// Pages that list them wait on this, so not for long.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := e.worker(ctx, "subscriptions/providers", struct{}{}, &out); err != nil {
		// A worker from before subscriptions has no such call. What was known stands for a little longer.
		e.subUntil = time.Now().Add(10 * time.Second)
		return e.subs
	}
	kinds := []SubKind{}
	for _, p := range out.Providers {
		if isSub(p.ID) && p.Authorization == subCode {
			kinds = append(kinds, SubKind{ID: p.ID, Name: firstOf(p.Name, p.ID), Usage: p.Usage})
		}
	}
	e.subs, e.subUntil = kinds, time.Now().Add(time.Minute)
	return kinds
}

// subName is what a kind of subscription is called, as the worker names it.
func (e *Ext) subName(ctx context.Context, kind string) string {
	for _, k := range e.subKinds(ctx) {
		if k.ID == kind {
			return k.Name
		}
	}
	return kind
}

// subLock is held while one person's subscription of one kind is signed in to or renewed on this server.
func (e *Ext) subLock(org, whose, kind string) func() {
	mu, _ := e.refreshing.LoadOrStore(org+"\x00sub\x00"+whose+"\x00"+kind, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// subConnect starts a person's sign-in to a kind of subscription, and answers with what they are shown. One
// they started before and did not finish is dropped. When it could not, it has answered.
func (e *Ext) subConnect(w http.ResponseWriter, r *http.Request, org, who, name, kind, slot, label string) (SubConnect, bool) {
	kind = strings.TrimSpace(kind)
	if e.off() {
		noWorker(w)
		return SubConnect{}, false
	}
	kinds := e.subKinds(r.Context())
	at := slices.IndexFunc(kinds, func(k SubKind) bool { return k.ID == kind })
	switch {
	case len(kinds) == 0:
		extensionapi.WriteError(w, http.StatusBadRequest, "unsupported", "this server's worker for hires was built without subscriptions; save a key instead with `cdrop hire credentials set --key KEY`")
		return SubConnect{}, false
	case at < 0:
		ids := make([]string, len(kinds))
		for i, k := range kinds {
			ids[i] = k.ID
		}
		bad(w, "say which subscription to connect: %s", strings.Join(ids, ", "))
		return SubConnect{}, false
	}
	var out struct {
		Authorization struct {
			Type      string `json:"type"`
			URL       string `json:"url"`
			ExpiresAt string `json:"expiresAt"`
			Code      string `json:"code"`
			Interval  int    `json:"interval"`
		} `json:"authorization"`
		State string `json:"state"`
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := e.worker(ctx, "subscriptions/authorize", map[string]string{"provider": kind}, &out); err != nil {
		extensionapi.WriteError(w, http.StatusBadGateway, "provider", fmt.Sprintf("%s could not be asked to sign you in: %v", kinds[at].Name, subWhy(err)))
		return SubConnect{}, false
	}
	a := out.Authorization
	until, err := time.Parse(time.RFC3339, a.ExpiresAt)
	if u, uerr := url.Parse(a.URL); a.Type != subCode || a.Code == "" || out.State == "" || err != nil || uerr != nil || u.Scheme != "https" || u.Host == "" {
		extensionapi.WriteError(w, http.StatusBadGateway, "provider", kinds[at].Name+" answered with no sign-in a hire can use")
		return SubConnect{}, false
	}
	if most := time.Now().Add(subStartTTL); until.After(most) {
		until = most
	}
	sealed, err := e.host.Seal(out.State)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return SubConnect{}, false
	}
	start := &subStart{ID: newID(), Provider: kind, Slot: slot, Label: label, State: sealed, Until: until.UTC()}
	if !credsChanged(w, e.changeCreds(org, who, name, func(cr *creds) error {
		// Only Add may create a new non-default slot. A reconnect can never
		// revive a slot disconnected during the authorization request.
		if slot != "" && label == "" {
			if k := cr.Keys[slot]; k == nil || k.Sub == nil || k.Provider != kind {
				return errNoCredential
			}
		}
		if label != "" && len(cr.Keys) >= maxSavedKeys {
			return errCredentialLimit
		}
		cr.SubStart = start
		return nil
	})) {
		return SubConnect{}, false
	}
	w.Header().Set("Cache-Control", "no-store")
	return SubConnect{Attempt: start.ID, Kind: kind, Name: kinds[at].Name, URL: a.URL, Code: a.Code, Interval: max(a.Interval, 1), Expires: start.Until}, true
}

// subWhy is why the worker's SDK refused, as people read it.
func subWhy(err error) error {
	var we *workerError
	if !errors.As(err, &we) {
		return err
	}
	switch we.Code {
	case "rate_limited":
		return errors.New("it is asked too often just now; try again in a minute")
	case "network_error":
		return errors.New("it could not be reached")
	case "provider_error":
		return errors.New("it answered with an error")
	case "unavailable":
		return errors.New("this server's worker for hires was built without subscriptions")
	}
	return err
}

// subFinish asks whether the person has approved the sign-in they started, and keeps the subscription once they
// have. When there is nothing to say of it, it has answered: the sign-in ran out, or was refused.
func (e *Ext) subFinish(w http.ResponseWriter, r *http.Request, org, who, name, kind, attempt string) (SubFinished, bool) {
	kind = strings.TrimSpace(kind)
	gone := func() (SubFinished, bool) {
		extensionapi.WriteError(w, http.StatusGone, "expired", "that sign-in ran out or was finished already: start it again")
		return SubFinished{}, false
	}
	if !isSub(kind) {
		return gone()
	}
	defer e.subLock(org, who, kind)()
	st, err := e.all(org)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return SubFinished{}, false
	}
	cr, err := e.read(st, org, who)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return SubFinished{}, false
	}
	if cr == nil || cr.SubStart == nil || cr.SubStart.Provider != kind ||
		(attempt == "" && cr.SubStart.Slot != "") || (attempt != "" && cr.SubStart.ID != attempt) {
		return gone()
	}
	start := *cr.SubStart
	// same reports whether the sign-in this asks about is still the one they have started.
	same := func(cr *creds) bool { return cr.SubStart != nil && cr.SubStart.ID == start.ID }
	drop := func() {
		_ = e.changeCreds(org, who, "", func(cr *creds) error {
			if !same(cr) {
				return errNoChange
			}
			cr.SubStart = nil
			return nil
		})
	}
	if time.Now().After(start.Until) {
		drop()
		return gone()
	}
	state, err := e.host.Unseal(start.State)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return SubFinished{}, false
	}
	var out struct {
		Status      string          `json:"status"`
		RetryAfter  int             `json:"retry_after"`
		State       string          `json:"state"`
		Credentials json.RawMessage `json:"credentials"`
		Models      []string        `json:"models"`
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	label := e.subName(r.Context(), kind)
	err = e.worker(ctx, "subscriptions/complete", map[string]string{"state": state}, &out)
	var we *workerError
	switch {
	case errors.As(err, &we) && (we.Code == "authorization_expired" || we.Code == "invalid_authorization"):
		drop()
		return gone()
	case errors.As(err, &we) && we.Code == "authorization_denied":
		drop()
		extensionapi.WriteError(w, http.StatusConflict, "denied", "the sign-in was declined at "+label+", so nothing changed")
		return SubFinished{}, false
	case errors.As(err, &we) && we.Code == "rate_limited":
		return SubFinished{Status: "pending", RetryAfter: 15}, true
	case err != nil:
		extensionapi.WriteError(w, http.StatusBadGateway, "provider", fmt.Sprintf("%s could not be asked whether you signed in: %v", label, subWhy(err)))
		return SubFinished{}, false
	}
	if out.Status != "connected" {
		if out.State != "" && out.State != state {
			// The provider is asked with another state from here on.
			if sealed, err := e.host.Seal(out.State); err == nil {
				_ = e.changeCreds(org, who, "", func(cr *creds) error {
					if !same(cr) {
						return errNoChange
					}
					cr.SubStart.State = sealed
					return nil
				})
			}
		}
		return SubFinished{Status: "pending", RetryAfter: max(out.RetryAfter, 1)}, true
	}
	k, err := e.subKey(kind, label, out.Credentials, out.Models)
	if err != nil {
		drop()
		extensionapi.WriteError(w, http.StatusBadGateway, "provider", err.Error())
		return SubFinished{}, false
	}
	kept := false
	err = e.changeCreds(org, who, name, func(cr *creds) error {
		// They took it back, or started another, while the provider was asked: this one is not kept.
		if kept = same(cr); !kept {
			return errNoChange
		}
		if cr.Keys == nil {
			cr.Keys = map[string]*savedKey{}
		}
		// A hire that names no model stays on the one the subscription before this started them on.
		slot := start.slot()
		if was := cr.Keys[slot]; was != nil {
			k.Meta.Label = was.Meta.Label
			if slices.Contains(k.Sub.Models, was.Model.Model) {
				k.Model.Model = was.Model.Model
			}
		}
		if start.Label != "" {
			k.Meta.Label = start.Label
		}
		cr.Keys[slot], cr.SubStart = k, nil
		return nil
	})
	if !credsChanged(w, err) {
		return SubFinished{}, false
	}
	if !kept {
		return gone()
	}
	e.wake()
	e.host.Log().Info("hires: a person connected a subscription", "org", org, "person", who, "kind", kind)
	return SubFinished{Status: "connected", Name: label, Account: k.Sub.Account}, true
}

// subKey is a subscription as it is kept: what the provider gave, sealed, with what the server reads of it.
func (e *Ext) subKey(kind, label string, given json.RawMessage, models []string) (*savedKey, error) {
	var g subGiven
	if err := json.Unmarshal(given, &g); err != nil || g.Provider != kind {
		return nil, errors.New(label + " answered with a sign-in that is not its own")
	}
	expires, err := time.Parse(time.RFC3339, g.ExpiresAt)
	if err != nil {
		return nil, errors.New(label + " answered with a sign-in that does not say when it ends")
	}
	sealed, err := e.host.Seal(string(given))
	if err != nil {
		return nil, err
	}
	// One whose models could not be listed is kept all the same, and serves nothing until it is signed in to
	// again: the sign-in is not thrown away for it.
	first := ""
	if len(models) > 0 {
		first = models[0]
	}
	return &savedKey{Model: Model{Provider: kind, Model: first}, Sealed: sealed, At: time.Now().UTC(),
		Sub: &subInfo{Name: label, Account: g.AccountEmail, Expires: expires.UTC(), Models: models}}, nil
}

// subFresh is how long what the provider gave must still last for a message to be served with it as it is:
// the longest a message runs, and a little more.
func (e *Ext) subFresh() time.Duration { return e.turnTimeout() + 5*time.Minute }

// subAgain is how a hire's subscription is signed in to again, as its messages say.
const subAgain = "sign in again under Credentials in the console, or with `cdrop hire credentials connect`"

// subAccess is the model and credentials one message of a hire on a subscription is served with: what the
// provider gave, renewed first when it is close to running out. Anything else is why the message gets no
// answer, worded for the person.
func (e *Ext) subAccess(ctx context.Context, org string, c hire) (Model, string, error) {
	if !c.authorizedSource() {
		return Model{}, "", fmt.Errorf("subscription requires payer control; choose another model")
	}
	defer e.subLock(org, c.ModelFrom, c.slot())()
	plain, err := e.subRenewed(ctx, org, c, true)
	if err != nil {
		return Model{}, "", err
	}
	return Model{Provider: subWorker, Model: c.Model.Model}, plain, nil
}

func (e *Ext) subRenewed(ctx context.Context, org string, c hire, again bool) (string, error) {
	st, err := e.all(org)
	if err != nil {
		return "", err
	}
	cr, err := e.read(st, org, c.ModelFrom)
	if err != nil {
		return "", err
	}
	var k *savedKey
	if cr != nil {
		k = cr.Keys[c.slot()]
	}
	owner := whose(st, c.ModelFrom)
	if k == nil || k.Provider != c.Provider || k.Sub == nil {
		return "", fmt.Errorf("it thinks with %s %s subscription, which is gone: %s", owner, e.subName(ctx, c.Provider), subAgain)
	}
	if !c.matchesPlan(k) {
		return "", errors.New("subscription sign-in changed; confirm payment again on the Model tab")
	}
	label := k.Sub.Name
	if k.Sub.Ended {
		return "", fmt.Errorf("%s %s sign-in ended: %s", owner, label, subAgain)
	}
	// serves is the sign-in to serve the message with, where the subscription serves the hire's model.
	serves := func(plain string, models []string) (string, error) {
		if !slices.Contains(models, c.Model.Model) {
			return "", fmt.Errorf("%s %s subscription does not serve %s: choose another model on the hire's Model tab", owner, label, c.Model.Model)
		}
		return plain, nil
	}
	plain, err := e.host.Unseal(k.Sealed)
	if err != nil {
		return "", err
	}
	if time.Until(k.Sub.Expires) > e.subFresh() {
		return serves(plain, k.Sub.Models)
	}
	var out struct {
		Credentials json.RawMessage `json:"credentials"`
		Models      []string        `json:"models"`
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = e.worker(rctx, "subscriptions/refresh", map[string]json.RawMessage{"credentials": json.RawMessage(plain)}, &out)
	cancel()
	var we *workerError
	if errors.As(err, &we) && we.Code == "reauthorization_required" {
		// Another server renewing the same sign-in may have just had the provider replace it: refused with the
		// one it replaced, the one kept now is tried, and the sign-in is ended only when that is refused too.
		if again {
			if !pause(ctx, refusedSettle) {
				return "", ctx.Err()
			}
			if now, err := e.all(org); err == nil {
				if cr := now.Creds[c.ModelFrom]; cr != nil && cr.Keys[c.slot()] != nil && cr.Keys[c.slot()].Sealed != k.Sealed {
					return e.subRenewed(ctx, org, c, false)
				}
			}
		}
		if _, err := e.subKeep(org, c, k.Sealed, func(now *savedKey) { now.Sub.Ended = true }); err != nil {
			e.host.Log().Error("hires: a subscription's ended sign-in was not marked so", "org", org, "kind", c.Provider, "err", err)
		}
		return "", fmt.Errorf("%s %s sign-in ended: %s", owner, label, subAgain)
	}
	if err == nil {
		var renewed *savedKey
		// A renewal that could not say what the subscription serves leaves that as it was.
		// One that says it serves nothing is believed.
		models := out.Models
		if models == nil {
			models = k.Sub.Models
		}
		if renewed, err = e.subKey(c.Provider, label, out.Credentials, models); err == nil {
			// It is kept before it is used: the provider may have ended the one it replaced.
			kept, err := e.subKeep(org, c, k.Sealed, func(now *savedKey) {
				now.Sealed, now.Sub.Expires, now.Sub.Models = renewed.Sealed, renewed.Sub.Expires, renewed.Sub.Models
				now.Sub.Account = firstOf(renewed.Sub.Account, now.Sub.Account)
				// It was just renewed, whatever a server refused with the one it replaced made of it meanwhile.
				now.Sub.Ended = false
				// What a hire that names no model starts on is one it still serves.
				if !slices.Contains(now.Sub.Models, now.Model.Model) {
					now.Model.Model = renewed.Model.Model
				}
			})
			switch {
			case err != nil:
				// The store would not take it, tried more than once. The message is served with it, as it is the
				// one that works now, and what is kept may be one the provider has ended.
				e.host.Log().Error("hires: a subscription's renewed sign-in was not kept", "org", org, "kind", c.Provider, "err", err)
			case !kept && again:
				// It was signed in to again, or taken away, while the provider was asked: what is kept now serves.
				return e.subRenewed(ctx, org, c, false)
			}
			return serves(string(out.Credentials), renewed.Sub.Models)
		}
	}
	// Not renewed, for a reason that is not the sign-in's: it serves as it is for as long as it lasts.
	if time.Until(k.Sub.Expires) > time.Minute {
		e.host.Log().Warn("hires: a subscription was not renewed, and is used as it is", "org", org, "kind", c.Provider, "err", err)
		return serves(plain, k.Sub.Models)
	}
	return "", fmt.Errorf("%s %s sign-in could not be renewed (%v): try again, or %s", owner, label, subWhy(err), subAgain)
}

// subKeep changes the subscription a hire thinks with where it is kept, and reports whether it did: not when it
// was replaced since it was read as was. A store that will not take the change is asked a few times.
func (e *Ext) subKeep(org string, c hire, was string, fn func(*savedKey)) (kept bool, err error) {
	for try := range 3 {
		if try > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		err = e.change(org, func(st *orgState) error {
			kept = false
			cr := st.Creds[c.ModelFrom]
			if cr == nil || cr.Keys[c.slot()] == nil || cr.Keys[c.slot()].Sub == nil || cr.Keys[c.slot()].Sealed != was {
				return errNoChange
			}
			fn(cr.Keys[c.slot()])
			kept = true
			return nil
		})
		if err == nil {
			break
		}
	}
	e.forget(org)
	return kept && err == nil, err
}

func (c hire) matchesPlan(k *savedKey) bool {
	return (c.SharedPlanAt.IsZero() || k.At.Equal(c.SharedPlanAt)) && (c.PersonalPlanAt.IsZero() || k.At.Equal(c.PersonalPlanAt))
}

func planUnchanged(st *orgState, who string, model Model, at time.Time) bool {
	cr := st.Creds[who]
	if cr == nil {
		return false
	}
	k := cr.Keys[model.slot()]
	return k != nil && k.Sub != nil && !k.Sub.Ended && k.Provider == model.Provider && k.At.Equal(at) && slices.Contains(k.Sub.Models, model.Model)
}

// subItem is a subscription among a person's saved credentials, as it is shown.
func subItem(kind string, k *savedKey, used []string) SavedItem {
	out := SavedItem{Kind: kind, Model: k.Model.Model, At: k.At, UsedBy: used, Subscription: true, Name: k.Sub.Name, Account: k.Sub.Account}
	for _, m := range k.Sub.Models {
		out.Models = append(out.Models, SubModel{ID: m, Name: shortModel(m)})
	}
	if k.Sub.Ended {
		out.Reconnect = "sign_in"
	}
	return out
}

// The calls that sign a person in, from a machine and from the console. They do the same thing.

type subAsk struct {
	Org     bool   `json:"org,omitempty"`
	Kind    string `json:"kind"`
	Attempt string `json:"attempt,omitempty"`
}

type webSubStart struct {
	subAsk
	Add   bool   `json:"add,omitempty"`
	Label string `json:"label,omitempty"`
	Slot  string `json:"slot,omitempty"`
}

func (e *Ext) handleSubConnect(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	e.handleSub(w, r, c, func(id, name, kind, _ string) (any, bool) { return e.subConnect(w, r, c.Org, id, name, kind, "", "") })
}

func (e *Ext) handleSubFinish(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	e.handleSub(w, r, c, func(id, name, kind, attempt string) (any, bool) {
		return e.subFinish(w, r, c.Org, id, name, kind, attempt)
	})
}

func (e *Ext) handleSub(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, do func(id, name, kind, attempt string) (any, bool)) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in subAsk
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if in.Org {
		bad(w, "subscriptions are personal only")
		return
	}
	id, name, ok := e.credsCaller(w, r, c, false, "connect", nil)
	if !ok {
		return
	}
	if out, ok := do(id, name, in.Kind, in.Attempt); ok {
		extensionapi.WriteJSON(w, http.StatusOK, out)
	}
}

func (e *Ext) handleWebSubConnect(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	var in webSubStart
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if in.Org {
		bad(w, "subscriptions are personal only")
		return
	}
	if id, ok := webCreds(w, c, false); ok {
		if in.Add || in.Label != "" {
			var valid bool
			in.Label, valid = credentialLabel(in.Label)
			if !valid || in.Slot != "" {
				bad(w, "enter a name of up to 80 characters for the new account")
				return
			}
			in.Slot = newID()
		}
		if out, ok := e.subConnect(w, r, c.Org, id, c.Name, r.PathValue("kind"), in.Slot, in.Label); ok {
			extensionapi.WriteJSON(w, http.StatusOK, out)
		}
	}
}

func (e *Ext) handleWebSubFinish(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	var in subAsk
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if in.Org {
		bad(w, "subscriptions are personal only")
		return
	}
	if id, ok := webCreds(w, c, false); ok {
		if out, ok := e.subFinish(w, r, c.Org, id, c.Name, r.PathValue("kind"), in.Attempt); ok {
			extensionapi.WriteJSON(w, http.StatusOK, out)
		}
	}
}
