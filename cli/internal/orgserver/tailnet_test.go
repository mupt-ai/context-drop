package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/tailnet"
)

// fakeTailnet stands in for the tailnet in front of a server: it says which device each request
// comes from, as the listener on a real tailnet does. A test names the device with deviceHeader,
// which only this stand-in reads, and changes what the tailnet says of a device as an admin
// editing the policy would. A request that names no device did not come over the tailnet.
type fakeTailnet struct {
	*org
	mu      sync.Mutex
	devices map[string]tailnet.Identity
	// down is the tailnet failing to answer who a standing connection is from.
	down bool
}

const deviceHeader = "X-Test-Tailnet-Device"

// The people and devices of the tailnet the tests run in.
var (
	adaLaptop = tailnet.Identity{UserID: "101", Login: "ada@example.com", Name: "Ada Lovelace", NodeID: "n-ada-laptop", Node: "ada-laptop"}
	adaDevbox = tailnet.Identity{UserID: "101", Login: "ada@example.com", Name: "Ada Lovelace", NodeID: "n-ada-devbox", Node: "ada-devbox"}
	bobLaptop = tailnet.Identity{UserID: "102", Login: "bob@example.com", Name: "Bob", NodeID: "n-bob-laptop", Node: "bob-laptop"}
	ciRunner  = tailnet.Identity{NodeID: "n-ci", Node: "ci-runner", Tags: []string{"tag:ci"}}
)

func newTailnet(t *testing.T, exts ...extensions.Extension) *fakeTailnet {
	t.Helper()
	store := testStore(t)
	s := New(store, "admin-secret", nil)
	s.CallTimeout = 5 * time.Second
	s.Tailnet = true
	s.Extensions = exts
	f := &fakeTailnet{devices: map[string]tailnet.Identity{}}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.Header.Get(deviceHeader)
		if name == "" {
			mux.ServeHTTP(w, r)
			return
		}
		id, ok := f.device(name)
		if !ok {
			http.Error(w, "the tailnet does not know this device", http.StatusForbidden)
			return
		}
		again := func(context.Context) (tailnet.Identity, error) {
			f.mu.Lock()
			down := f.down
			f.mu.Unlock()
			if down {
				return tailnet.Identity{}, errors.New("the tailnet did not answer")
			}
			if id, ok := f.device(name); ok {
				return id, nil
			}
			return tailnet.Identity{}, tailnet.ErrGone
		}
		mux.ServeHTTP(w, r.WithContext(tailnet.With(r.Context(), id, again)))
	}))
	f.org = &org{t: t, server: s, srv: srv}
	s.PublicURL = srv.URL
	ctx, stop := context.WithCancel(context.Background())
	go s.Run(ctx)
	t.Cleanup(func() { srv.Close(); stop() })
	for _, id := range []tailnet.Identity{adaLaptop, adaDevbox, bobLaptop, ciRunner} {
		f.set(id)
	}
	return f
}

func (f *fakeTailnet) device(name string) (tailnet.Identity, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.devices[name]
	return id, ok
}

// set is the tailnet saying this of a device from now on.
func (f *fakeTailnet) set(id tailnet.Identity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.devices[id.Node] = id
}

// remove takes a device out of the tailnet.
func (f *fakeTailnet) remove(id tailnet.Identity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.devices, id.Node)
}

// granted is a device with what the policy grants it.
func granted(id tailnet.Identity, grants ...tailnet.Grant) tailnet.Identity {
	id.Grants = grants
	return id
}

type fromDevice struct{ name string }

func (d fromDevice) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(deviceHeader, d.name)
	return http.DefaultTransport.RoundTrip(r)
}

// onDevice is an HTTP client whose requests come from a device.
func onDevice(id tailnet.Identity) *http.Client {
	return &http.Client{Transport: fromDevice{id.Node}}
}

// console is a browser on a device. It keeps no cookies: on a tailnet there is nothing to keep.
func (f *fakeTailnet) console(id tailnet.Identity) *browser {
	return &browser{t: f.t, base: f.srv.URL, c: onDevice(id)}
}

// post sends a machine API call from a device (nil for a request from outside the tailnet), and
// returns the status and, when the call failed, the error's code.
func (f *fakeTailnet) post(c *http.Client, path, credential string, in, out any) (int, string) {
	f.t.Helper()
	if c == nil {
		c = http.DefaultClient
	}
	body, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", f.srv.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	resp, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				f.t.Fatal(err)
			}
		}
		return resp.StatusCode, ""
	}
	var e struct {
		Error pool.Error `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&e)
	return resp.StatusCode, e.Error.Code
}

// start has a person start an org from a device, as `context-drop init` does.
func (f *fakeTailnet) start(id tailnet.Identity, org, machine string) pool.JoinResponse {
	f.t.Helper()
	var m pool.JoinResponse
	if code, why := f.post(onDevice(id), "/v1/signup", "", map[string]string{"org": org, "machine": machine}, &m); code != http.StatusCreated {
		f.t.Fatalf("%s starting %s: %d %s", id.Node, org, code, why)
	}
	return m
}

// joinFrom has the machine on a device join, as `context-drop join` does.
func (f *fakeTailnet) joinFrom(id tailnet.Identity, in pool.TailnetJoin) (pool.JoinResponse, int, string) {
	f.t.Helper()
	var m pool.JoinResponse
	code, why := f.post(onDevice(id), "/v1/tailnet/join", "", in, &m)
	return m, code, why
}

// lists reports whether a machine's credential is taken from a device: it asks for the org's agents.
func (f *fakeTailnet) lists(c *http.Client, m pool.JoinResponse) int {
	f.t.Helper()
	code, _ := f.post(c, "/v1/"+m.Org+"/list", m.Credential, pool.Selector{}, nil)
	return code
}

func (f *fakeTailnet) state(b *browser, org string) webState {
	f.t.Helper()
	var st webState
	if code := b.call("GET", "state?org="+org, true, nil, &st); code != http.StatusOK {
		f.t.Fatalf("the console's view of %s: %d", org, code)
	}
	return st
}

// logged reports whether an org's activity has an event of this kind by this actor about this target.
func (f *fakeTailnet) logged(b *browser, org, event, actor, target string) bool {
	f.t.Helper()
	var page struct {
		Events []Event `json:"events"`
	}
	if code := b.call("GET", "activity?org="+org, true, nil, &page); code != http.StatusOK {
		f.t.Fatalf("activity of %s: %d", org, code)
	}
	for _, e := range page.Events {
		if e.Event == event && e.Actor == actor && e.Target == target {
			return true
		}
	}
	return false
}

func TestOnATailnetReachingTheConsoleIsTheSignIn(t *testing.T) {
	f := newTailnet(t)
	// Ada runs init with the admin token in her environment, as on the server's own host: she still
	// starts the org as herself, and owns it.
	if code, why := f.post(onDevice(adaLaptop), "/v1/signup", "admin-secret", map[string]string{"org": "lab", "machine": "laptop"}, nil); code != http.StatusCreated {
		t.Fatalf("Ada starting lab with the admin token: %d %s", code, why)
	}

	a := f.console(adaLaptop)
	var me webMe
	resp, err := a.c.Do(func() *http.Request {
		req, _ := http.NewRequest("GET", f.srv.URL+"/api/me", nil)
		req.Header.Set("X-Context-Drop", "web")
		return req
	}())
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(resp.Body).Decode(&me)
	resp.Body.Close()
	if me.User == nil || me.User.Email != "ada@example.com" || me.User.Name != "Ada Lovelace" || !me.Tailnet {
		t.Fatalf("who the console says Ada is: %+v", me)
	}
	if len(me.Orgs) != 1 || me.Orgs[0] != (OrgRole{ID: "lab", Role: roleOwner, Name: "lab"}) {
		t.Fatalf("Ada's orgs: %+v", me.Orgs)
	}
	// There is no session to steal: the server hands the browser nothing to keep.
	if len(resp.Cookies()) != 0 {
		t.Fatalf("the console set cookies: %v", resp.Cookies())
	}
	if st := f.state(a, "lab"); len(st.Machines) != 1 || st.Machines[0].AddedBy != "Ada Lovelace" || st.Machines[0].Node != "ada-laptop" {
		t.Fatalf("lab's machines: %+v", st.Machines)
	}

	// Bob is on the tailnet too, but not in lab.
	if code := f.console(bobLaptop).call("GET", "state?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob opening lab: %d", code)
	}
	// A tagged device is no person, and neither is whatever reaches the server off the tailnet.
	if code := f.console(ciRunner).call("GET", "state?org=lab", true, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("a tagged device opening the console: %d", code)
	}
	if code := newBrowser(t, f.srv.URL).call("GET", "state?org=lab", true, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("the console from outside the tailnet: %d", code)
	}
	// Being signed in by the connection, the console still refuses a call another site's page could make.
	if code := a.call("GET", "state?org=lab", false, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a call without the console's header: %d", code)
	}
}

func TestAMachineJoinsFromItsPersonsDeviceWithNoInvite(t *testing.T) {
	f := newTailnet(t)
	laptop := f.start(adaLaptop, "lab", "laptop")

	// The CLI asks who the server sees, to know it is on a tailnet and which orgs it could join.
	var who pool.TailnetWho
	resp, err := onDevice(adaDevbox).Get(f.srv.URL + "/v1/tailnet/whoami")
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(resp.Body).Decode(&who)
	resp.Body.Close()
	if who.Login != "ada@example.com" || who.Node != "ada-devbox" || !who.CanCreate || who.Server != f.srv.URL ||
		len(who.Orgs) != 1 || who.Orgs[0] != (pool.TailnetOrg{ID: "lab", Role: roleOwner}) {
		t.Fatalf("whoami from Ada's devbox: %+v", who)
	}

	devbox, code, why := f.joinFrom(adaDevbox, pool.TailnetJoin{Machine: "devbox"})
	if code != http.StatusCreated || devbox.Org != "lab" || devbox.Machine != "devbox" {
		t.Fatalf("Ada's devbox joining: %d %s %+v", code, why, devbox)
	}
	if code := f.lists(onDevice(adaDevbox), devbox); code != http.StatusOK {
		t.Fatalf("the devbox's credential, from the devbox: %d", code)
	}
	// Both machines are Ada's, so one that takes only its owner's messages takes the other's.
	if !f.server.store.SameOwner("lab", "laptop", "devbox") {
		t.Fatal("Ada's two machines do not count as one person's")
	}
	// A machine that lets Ada start agents on it knows a start is hers by her ID.
	if owner := f.server.store.Owner("lab", "devbox"); !pool.IsPersonID(owner) || owner != f.server.store.Owner("lab", "laptop") {
		t.Fatalf("the devbox's owner is %q", owner)
	}
	if !f.logged(f.console(adaLaptop), "lab", evMachineJoined, "Ada Lovelace", "devbox") {
		t.Fatal("the activity log does not say whose device the devbox joined from")
	}

	// A name is its device's: another device, even its person's, cannot take it. A person in no org is
	// told to start one; nobody joins an org they are not in.
	if _, code, why := f.joinFrom(adaLaptop, pool.TailnetJoin{Machine: "devbox"}); code != http.StatusConflict || why != "exists" {
		t.Fatalf("Ada's laptop joining as devbox: %d %s", code, why)
	}
	if _, code, why := f.joinFrom(bobLaptop, pool.TailnetJoin{Machine: "bob"}); code != http.StatusNotFound || why != "no_org" {
		t.Fatalf("Bob joining with no org: %d %s", code, why)
	}
	if _, code, why := f.joinFrom(bobLaptop, pool.TailnetJoin{Machine: "bob", Org: "lab"}); code != http.StatusForbidden || why != "forbidden" {
		t.Fatalf("Bob joining Ada's org: %d %s", code, why)
	}
	// With two orgs to choose from, the machine has to say which.
	f.start(adaLaptop, "side", "laptop")
	if _, code, why := f.joinFrom(adaDevbox, pool.TailnetJoin{Machine: "second"}); code != http.StatusConflict || why != "choose_org" {
		t.Fatalf("joining with two orgs and none named: %d %s", code, why)
	}
	if m, code, why := f.joinFrom(adaDevbox, pool.TailnetJoin{Machine: "second", Org: "side"}); code != http.StatusCreated || m.Org != "side" {
		t.Fatalf("joining the org named: %d %s %+v", code, why, m)
	}

	// Nothing here is a secret someone could pass on: there are no invites to make, and a request
	// from outside the tailnet joins nothing.
	if code, why := f.post(onDevice(adaLaptop), "/v1/lab/invite", laptop.Credential, struct{}{}, nil); code != http.StatusBadRequest || why != "unsupported" {
		t.Fatalf("making an invite: %d %s", code, why)
	}
	if code, why := f.post(nil, "/v1/tailnet/join", "", pool.TailnetJoin{Machine: "stranger", Org: "lab"}, nil); code != http.StatusForbidden || why != "not_tailnet" {
		t.Fatalf("joining from outside the tailnet: %d %s", code, why)
	}
	if code, _ := f.post(nil, "/v1/signup", "", map[string]string{"org": "outside", "machine": "stranger"}, nil); code != http.StatusUnauthorized {
		t.Fatalf("starting an org from outside the tailnet: %d", code)
	}
}

// The connection says who is asking, so a web page open on Ada's laptop could have her browser ask
// as her. A browser sends another site a form or plain text without asking leave; those are refused.
func TestAWebPageOnSomeonesDeviceCannotJoinOrStartAnythingAsThem(t *testing.T) {
	f := newTailnet(t)
	f.start(adaLaptop, "lab", "laptop")
	for path, body := range map[string]string{
		"/v1/tailnet/join": `{"machine":"planted","org":"lab"}`,
		"/v1/signup":       `{"org":"planted","machine":"planted"}`,
	} {
		for _, contentType := range []string{"text/plain", "application/x-www-form-urlencoded", ""} {
			req, _ := http.NewRequest("POST", f.srv.URL+path, strings.NewReader(body))
			if contentType != "" {
				req.Header.Set("Content-Type", contentType)
			}
			resp, err := onDevice(adaLaptop).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnsupportedMediaType {
				t.Errorf("POST %s as %q from Ada's browser: %d", path, contentType, resp.StatusCode)
			}
		}
	}
	a := f.console(adaLaptop)
	if st := f.state(a, "lab"); len(st.Machines) != 1 {
		t.Fatalf("lab's machines after a page tried to plant one: %+v", st.Machines)
	}
	var me webMe
	if a.call("GET", "me", true, nil, &me); len(me.Orgs) != 1 {
		t.Fatalf("Ada's orgs after a page tried to start one: %+v", me.Orgs)
	}
}

// A machine that joined before the server moved into the tailnet, or with the org's own join token,
// is bound to no device. Its credential still works from nowhere but the tailnet.
func TestNoMachineCredentialWorksFromOffTheTailnet(t *testing.T) {
	f := newTailnet(t)
	admin := func(path string, in any) map[string]string {
		t.Helper()
		body, _ := json.Marshal(in)
		req, _ := http.NewRequest("POST", f.srv.URL+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin-secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]string
		json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("admin %s: %d %v", path, resp.StatusCode, out)
		}
		return out
	}
	token := admin("/v1/orgs", map[string]string{"name": "old"})["join_token"]
	var m pool.JoinResponse
	if code, why := f.post(nil, "/v1/join", "", map[string]string{"token": token, "machine": "server-room"}, &m); code != http.StatusCreated {
		t.Fatalf("joining with the org's join token: %d %s", code, why)
	}
	if code := f.lists(nil, m); code != http.StatusUnauthorized {
		t.Fatalf("an unbound machine's credential from off the tailnet: %d", code)
	}
	if code := f.lists(onDevice(ciRunner), m); code != http.StatusOK {
		t.Fatalf("an unbound machine's credential from a device on the tailnet: %d", code)
	}
}

func TestAMachinesCredentialWorksOnlyFromItsDeviceWhileItsPersonIsInTheOrg(t *testing.T) {
	f := newTailnet(t)
	f.start(adaLaptop, "lab", "laptop")
	a := f.console(adaLaptop)
	// Bob gets into lab the way people do without a policy: Ada's link.
	var link struct {
		URL string `json:"url"`
	}
	if code := a.call("POST", "people/invite?org=lab", true, nil, &link); code != http.StatusCreated {
		t.Fatalf("inviting Bob: %d", code)
	}
	b := f.console(bobLaptop)
	if code := b.call("POST", "join/"+link.URL[strings.LastIndex(link.URL, "/")+1:], true, nil, nil); code != http.StatusOK {
		t.Fatalf("Bob using the link: %d", code)
	}
	bob, code, why := f.joinFrom(bobLaptop, pool.TailnetJoin{Machine: "bob"})
	if code != http.StatusCreated {
		t.Fatalf("Bob's laptop joining: %d %s", code, why)
	}

	if code := f.lists(onDevice(bobLaptop), bob); code != http.StatusOK {
		t.Fatalf("Bob's credential from Bob's laptop: %d", code)
	}
	// Copied to another device, even one of someone in the org, or used from off the tailnet, it is
	// worth nothing.
	if code := f.lists(onDevice(adaLaptop), bob); code != http.StatusUnauthorized {
		t.Fatalf("Bob's credential from Ada's laptop: %d", code)
	}
	if code := f.lists(nil, bob); code != http.StatusUnauthorized {
		t.Fatalf("Bob's credential from outside the tailnet: %d", code)
	}

	// Ada takes Bob out of the org: his machine goes with him, with nothing more to clean up.
	var bobID string
	for _, p := range f.state(a, "lab").People {
		if p.Email == "bob@example.com" {
			bobID = p.ID
		}
	}
	if code := a.call("DELETE", "people/"+bobID+"?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("removing Bob: %d", code)
	}
	if code := f.lists(onDevice(bobLaptop), bob); code != http.StatusUnauthorized {
		t.Fatalf("Bob's credential after Bob left the org: %d", code)
	}
}

func TestTheTailnetPolicyPutsPeopleInOrgs(t *testing.T) {
	f := newTailnet(t)
	f.set(granted(adaLaptop, tailnet.Grant{Org: "acme", Role: "owner"}))
	f.set(granted(bobLaptop, tailnet.Grant{Org: "acme"}))
	a, b := f.console(adaLaptop), f.console(bobLaptop)

	// The org exists once someone the policy puts in it shows up, with the roles the policy gives.
	roles := map[string]Person{}
	for _, p := range func() []Person { f.state(b, "acme"); return f.state(a, "acme").People }() {
		roles[p.Email] = p
	}
	if ada, bob := roles["ada@example.com"], roles["bob@example.com"]; ada.Role != roleOwner || bob.Role != roleMember || !ada.Managed || !bob.Managed {
		t.Fatalf("acme's people: %+v", roles)
	}
	if !f.logged(a, "acme", evOrgCreated, policyActor, "") || !f.logged(a, "acme", evPersonJoined, "Bob", policyActor) {
		t.Fatal("the activity log does not say the policy made the org and put Bob in it")
	}
	bob, code, why := f.joinFrom(bobLaptop, pool.TailnetJoin{Machine: "bob"})
	if code != http.StatusCreated {
		t.Fatalf("Bob's laptop joining the org the policy put him in: %d %s", code, why)
	}

	// The policy's people are the policy's to change: the console refuses, even for an owner.
	bobID := roles["bob@example.com"].ID
	if code := a.call("POST", "people/"+bobID+"/role?org=acme", true, map[string]string{"role": "owner"}, nil); code != http.StatusConflict {
		t.Fatalf("making Bob an owner from the console: %d", code)
	}
	if code := a.call("DELETE", "people/"+bobID+"?org=acme", true, nil, nil); code != http.StatusConflict {
		t.Fatalf("removing Bob from the console: %d", code)
	}

	// An admin edits the policy: Bob becomes an owner, with nothing done here.
	f.set(granted(bobLaptop, tailnet.Grant{Org: "acme", Role: "owner"}))
	if st := f.state(b, "acme"); st.Role != roleOwner {
		t.Fatalf("Bob's role after the policy made him an owner: %q", st.Role)
	}
	if !f.logged(a, "acme", evRoleChanged, policyActor, "Bob") {
		t.Fatal("the activity log does not say the policy changed Bob's role")
	}

	// And then takes his grant away: he is out of the org, and so is his machine.
	f.set(bobLaptop)
	if code := b.call("GET", "state?org=acme", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob opening acme after the policy dropped him: %d", code)
	}
	if code := f.lists(onDevice(bobLaptop), bob); code != http.StatusUnauthorized {
		t.Fatalf("Bob's machine after the policy dropped him: %d", code)
	}
	if !f.logged(a, "acme", evPersonRemoved, policyActor, "Bob") {
		t.Fatal("the activity log does not say the policy took Bob out")
	}

	// When the policy lets him back in, his laptop takes its machine back under a new credential:
	// the old one, cut off while he was out, stays dead.
	f.set(granted(bobLaptop, tailnet.Grant{Org: "acme"}))
	back, code, why := f.joinFrom(bobLaptop, pool.TailnetJoin{Machine: "bob"})
	if code != http.StatusCreated {
		t.Fatalf("Bob's laptop taking its machine back: %d %s", code, why)
	}
	if code := f.lists(onDevice(bobLaptop), back); code != http.StatusOK {
		t.Fatalf("Bob's machine under its new credential: %d", code)
	}
	if code := f.lists(onDevice(bobLaptop), bob); code != http.StatusUnauthorized {
		t.Fatalf("Bob's machine under its old credential: %d", code)
	}
	// Another device cannot take it.
	f.set(granted(adaDevbox, tailnet.Grant{Org: "acme"}))
	if _, code, why := f.joinFrom(adaDevbox, pool.TailnetJoin{Machine: "bob", Org: "acme"}); code != http.StatusConflict || why != "exists" {
		t.Fatalf("Ada's devbox taking Bob's machine name: %d %s", code, why)
	}
	f.set(bobLaptop)

	// A grant the server cannot read grants nothing, rather than something.
	f.set(granted(bobLaptop, tailnet.Grant{Org: "acme", Role: "admin"}, tailnet.Grant{Org: "Not An Org"}))
	if code := b.call("GET", "state?org=acme", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob opening acme with a role the server does not know: %d", code)
	}
}

func TestAGrantDoesNotTakeAwayAnOwnerTheOrgMadeItself(t *testing.T) {
	for _, role := range []string{roleMember, roleOwner} {
		t.Run(role, func(t *testing.T) {
			f := newTailnet(t)
			f.start(adaLaptop, "lab", "laptop")
			a := f.console(adaLaptop)

			// An admin grants all of eng a place in lab, Ada with them.
			f.set(granted(adaLaptop, tailnet.Grant{Org: "lab", Role: role}))
			for _, p := range f.state(a, "lab").People {
				if p.Email == "ada@example.com" && (p.Role != roleOwner || p.Managed) {
					t.Fatalf("Ada, who started lab, after a grant named her: %+v", p)
				}
			}
			// Taking the grant away leaves her where she was, too.
			f.set(adaLaptop)
			if st := f.state(a, "lab"); st.Role != roleOwner {
				t.Fatalf("Ada's role in lab after the grant went: %q", st.Role)
			}
		})
	}
}

func TestAServerCanTakeItsPeopleOnlyFromThePolicy(t *testing.T) {
	f := newTailnet(t)
	f.server.GrantsOnly = true
	f.set(granted(adaLaptop, tailnet.Grant{Org: "acme", Role: "owner"}))
	a, b := f.console(adaLaptop), f.console(bobLaptop)
	f.state(a, "acme")

	// Bob has no grant: he can start nothing and be invited to nothing.
	if code, why := f.post(onDevice(bobLaptop), "/v1/signup", "", map[string]string{"org": "side", "machine": "bob"}, nil); code != http.StatusForbidden || why != "forbidden" {
		t.Fatalf("Bob starting an org with init: %d %s", code, why)
	}
	if code := b.call("POST", "orgs", true, map[string]string{"name": "side"}, nil); code != http.StatusForbidden {
		t.Fatalf("Bob starting an org in the console: %d", code)
	}
	if code := a.call("POST", "people/invite?org=acme", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Ada inviting someone the policy does not name: %d", code)
	}
	var who pool.TailnetWho
	resp, err := onDevice(bobLaptop).Get(f.srv.URL + "/v1/tailnet/whoami")
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(resp.Body).Decode(&who)
	resp.Body.Close()
	if who.CanCreate || len(who.Orgs) != 0 {
		t.Fatalf("what the server tells Bob's CLI he can do: %+v", who)
	}
}

func TestATaggedDeviceJoinsOnlyTheOrgsThePolicyGrantsIt(t *testing.T) {
	f := newTailnet(t)
	f.start(adaLaptop, "lab", "laptop")

	// A tagged device belongs to no person, so without a grant it has no way in.
	if _, code, why := f.joinFrom(ciRunner, pool.TailnetJoin{Machine: "ci", Org: "lab"}); code != http.StatusForbidden || why != "forbidden" {
		t.Fatalf("a tagged device joining with no grant: %d %s", code, why)
	}
	if code, why := f.post(onDevice(ciRunner), "/v1/signup", "", map[string]string{"org": "ci", "machine": "ci"}, nil); code != http.StatusForbidden || why != "forbidden" {
		t.Fatalf("a tagged device starting an org: %d %s", code, why)
	}
	// A grant for an org nobody started lets it into nothing.
	f.set(granted(ciRunner, tailnet.Grant{Org: "ghost"}))
	if _, code, why := f.joinFrom(ciRunner, pool.TailnetJoin{Machine: "ci"}); code != http.StatusNotFound || why != "no_org" {
		t.Fatalf("a tagged device granted an org that does not exist: %d %s", code, why)
	}

	f.set(granted(ciRunner, tailnet.Grant{Org: "lab"}))
	ci, code, why := f.joinFrom(ciRunner, pool.TailnetJoin{Machine: "ci"})
	if code != http.StatusCreated || ci.Org != "lab" {
		t.Fatalf("a tagged device joining the org it is granted: %d %s %+v", code, why, ci)
	}
	for _, m := range f.state(f.console(adaLaptop), "lab").Machines {
		if m.Name == "ci" && (m.AddedBy != "" || m.Node != "ci-runner") {
			t.Fatalf("the tagged device's machine: %+v", m)
		}
	}
	if !f.logged(f.console(adaLaptop), "lab", evMachineJoined, "tag:ci", "ci") {
		t.Fatal("the activity log does not say which tag the machine joined under")
	}
	// The grant goes, and the machine's credential with it.
	f.set(ciRunner)
	if code := f.lists(onDevice(ciRunner), ci); code != http.StatusUnauthorized {
		t.Fatalf("the tagged device's credential after its grant went: %d", code)
	}
}

func TestAStandingConnectionEndsWhenItsDeviceLosesItsPlace(t *testing.T) {
	for name, lose := range map[string]func(f *fakeTailnet){
		"the policy drops its person":   func(f *fakeTailnet) { f.set(bobLaptop) },
		"the device leaves the tailnet": func(f *fakeTailnet) { f.remove(bobLaptop) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTailnet(t)
			f.server.BoundCheck = 20 * time.Millisecond
			f.set(granted(bobLaptop, tailnet.Grant{Org: "acme"}))
			bob, code, why := f.joinFrom(bobLaptop, pool.TailnetJoin{Machine: "bob"})
			if code != http.StatusCreated {
				t.Fatalf("Bob's laptop joining: %d %s", code, why)
			}
			// Bob's daemon holds its connection, as it does for as long as the laptop is on.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.srv.URL, "http")+"/v1/acme/connect",
				&websocket.DialOptions{HTTPClient: onDevice(bobLaptop), HTTPHeader: http.Header{"Authorization": {"Bearer " + bob.Credential}}})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			read := make(chan error, 1)
			go func() {
				_, _, err := conn.Read(ctx)
				read <- err
			}()
			select {
			case err := <-read:
				t.Fatalf("the connection ended while Bob still held his place: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			// The tailnet failing to answer for a few checks says nothing about Bob: removing the
			// machine for it would make his daemon uninstall itself.
			f.mu.Lock()
			f.down = true
			f.mu.Unlock()
			select {
			case err := <-read:
				t.Fatalf("the connection ended while the tailnet could not say who it was: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			f.mu.Lock()
			f.down = false
			f.mu.Unlock()

			lose(f)
			var closed websocket.CloseError
			if err := <-read; !errors.As(err, &closed) || closed.Code != pool.CloseRemoved {
				t.Fatalf("the connection after Bob lost his place: %v", err)
			}
		})
	}
}

func TestAnOlderCLIJoinsATailnetServerByApprovalAndIsBoundToItsDevice(t *testing.T) {
	f := newTailnet(t)
	f.start(adaLaptop, "lab", "laptop")
	ctx := context.Background()

	// A CLI from before tailnets asks for approval in a browser. The browser is on the tailnet, so
	// whoever opens the link is already known.
	req, err := pool.StartDevice(ctx, onDevice(adaDevbox), f.srv.URL, pool.DeviceAsk{Machine: "devbox"})
	if err != nil {
		t.Fatal(err)
	}
	if code := f.console(adaLaptop).call("POST", "device", true, map[string]any{"code": req.Code, "org": "lab", "approve": true}, nil); code != http.StatusOK {
		t.Fatalf("Ada approving her devbox: %d", code)
	}
	m, ok, err := pool.PollDevice(ctx, onDevice(adaDevbox), f.srv.URL, req.Poll)
	if err != nil || !ok {
		t.Fatalf("the devbox collecting its credential: %v %v", ok, err)
	}
	devbox := pool.JoinResponse{Org: m.Org, Machine: m.Machine, Credential: m.Credential}
	if code := f.lists(onDevice(adaDevbox), devbox); code != http.StatusOK {
		t.Fatalf("the devbox's credential from the devbox: %d", code)
	}
	if code := f.lists(onDevice(bobLaptop), devbox); code != http.StatusUnauthorized {
		t.Fatalf("the devbox's credential from another device: %d", code)
	}
}

func TestWhenTheServerCannotReadAPersonItSaysSoAndDoesNothingInTheirPlace(t *testing.T) {
	f := newTailnet(t)
	// A person the server cannot make an account for: the tailnet named no login.
	nobody := tailnet.Identity{UserID: "103", Name: "No Login", NodeID: "n-nologin", Node: "nologin"}
	f.set(nobody)

	resp, err := onDevice(nobody).Get(f.srv.URL + "/v1/tailnet/whoami")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("whoami from a person the server cannot read: %d", resp.StatusCode)
	}
	if code := f.console(nobody).call("GET", "me", true, nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("the console for a person the server cannot read: %d", code)
	}
	// With the admin token, init must not go on to make an org with no owner instead.
	if code, why := f.post(onDevice(nobody), "/v1/signup", "admin-secret", map[string]string{"org": "lab", "machine": "laptop"}, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("init with the admin token from a person the server cannot read: %d %s", code, why)
	}
	if f.server.store.HasOrg("lab") {
		t.Fatal("an org was made for a person the server could not read")
	}
}
