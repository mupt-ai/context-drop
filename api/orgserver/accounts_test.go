package orgserver

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/api/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
)

// newAccounts serves an org server where people sign in, at a stand-in for GitHub and Google. Org
// acme is on it already, started the old way: no people in it.
func newAccounts(t *testing.T, exts ...extensionapi.Extension) (*org, *logintest.Provider) {
	t.Helper()
	o := newOrg(t, exts...)
	p := logintest.New()
	t.Cleanup(p.Close)
	google := GoogleLogin(p.ClientID, p.ClientSecret)
	google.AuthURL, google.TokenURL, google.UserURL = p.URL+"/google/auth", p.URL+"/google/token", p.URL+"/google/userinfo"
	o.server.Logins = []*Login{GitHubLogin(p.ClientID, p.ClientSecret, p.URL, p.URL+"/api"), google}
	return o, p
}

// signIn clicks a provider's button and follows the browser through the provider and back. It
// returns where the browser ends up.
func (b *browser) signIn(provider, next string) *url.URL {
	b.t.Helper()
	resp, err := b.c.Get(b.base + "/auth/" + provider + "/start?next=" + url.QueryEscape(next))
	if err != nil {
		b.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.Request.URL
}

// me asks who the browser is signed in as.
func (b *browser) me() webMe {
	b.t.Helper()
	var me webMe
	if code := b.call("GET", "me", true, nil, &me); code != http.StatusOK {
		b.t.Fatalf("me: %d", code)
	}
	return me
}

// signInAs is a browser signed in as who, through GitHub.
func signInAs(t *testing.T, o *org, p *logintest.Provider, who logintest.Person) (*browser, User) {
	t.Helper()
	b := newBrowser(t, o.srv.URL)
	p.Seat(who)
	if at := b.signIn("github", "/"); at.Fragment != "" {
		t.Fatalf("sign-in as %s: %s", who.Email, at)
	}
	me := b.me()
	if me.User == nil {
		t.Fatalf("sign-in as %s made no session", who.Email)
	}
	return b, *me.User
}

var (
	ada     = logintest.Person{ID: "1001", Email: "Ada@Example.com", Name: "Ada Lovelace", Verified: true}
	bob     = logintest.Person{ID: "1002", Email: "bob@example.com", Name: "Bob", Verified: true}
	mallory = logintest.Person{ID: "666", Email: "mallory@example.com", Name: "Mallory", Verified: true}
)

func TestPeopleSignInWithGitHubOrGoogle(t *testing.T) {
	o, p := newAccounts(t)
	b := newBrowser(t, o.srv.URL)
	if me := b.me(); me.User != nil || strings.Join(me.Logins, " ") != "github google" {
		t.Fatalf("signed out: %+v", me)
	}

	// Signing in comes back to the page the person was on, and nowhere off the dashboard.
	p.Seat(ada)
	if at := b.signIn("github", "/device?code=ABCD-EFGH"); at.String() != o.srv.URL+"/device?code=ABCD-EFGH" {
		t.Fatalf("came back to %s", at)
	}
	me := b.me()
	if me.User == nil || me.User.Email != "ada@example.com" || me.User.Name != "Ada Lovelace" || len(me.Orgs) != 0 {
		t.Fatalf("after GitHub: %+v", me)
	}
	// An owner who opens a machine's request signed out lands on it once signed in.
	if at := newBrowser(t, o.srv.URL).signIn("github", "/approve?code=ABCD-EFGH"); at.String() != o.srv.URL+"/approve?code=ABCD-EFGH" {
		t.Errorf("came back to %s", at)
	}
	for _, next := range []string{"//evil.example/new", "https://evil.example/new", "/d/some-drop"} {
		if at := newBrowser(t, o.srv.URL).signIn("github", next); at.String() != o.srv.URL+"/" {
			t.Errorf("next=%s came back to %s", next, at)
		}
	}

	// The same verified email at Google is the same person; another email is someone else.
	g := newBrowser(t, o.srv.URL)
	p.Seat(logintest.Person{ID: "google-7", Email: "ada@example.com", Name: "Ada L.", Verified: true})
	g.signIn("google", "/")
	if got := g.me().User; got == nil || got.ID != me.User.ID {
		t.Fatalf("Google with Ada's email is %+v, not %+v", got, me.User)
	}
	if _, other := signInAs(t, o, p, bob); other.ID == me.User.ID {
		t.Fatal("Bob is Ada")
	}

	// A person's email follows their account. Once Bob moves his GitHub account to a new address,
	// whoever holds the old one is not Bob.
	bb, bobUser := signInAs(t, o, p, bob)
	moved := bob
	moved.Email = "bob@new.example.com"
	if _, got := signInAs(t, o, p, moved); got.ID != bobUser.ID || got.Email != "bob@new.example.com" || bb.me().User.Email != got.Email {
		t.Fatalf("Bob after changing his email: %+v, was %+v", got, bobUser)
	}
	p.Seat(logintest.Person{ID: "google-9", Email: "bob@example.com", Name: "New Bob", Verified: true})
	g.signIn("google", "/")
	if got := g.me().User; got == nil || got.ID == bobUser.ID {
		t.Fatalf("the new holder of Bob's old email is %+v", got)
	}

	// An email the provider has not verified is nobody's: no session, and no way into Ada's account.
	for _, provider := range []string{"github", "google"} {
		x := newBrowser(t, o.srv.URL)
		p.Seat(logintest.Person{ID: "666", Email: "ada@example.com", Name: "Mallory"})
		if at := x.signIn(provider, "/"); at.Fragment != "signin=unverified" || x.me().User != nil {
			t.Errorf("%s with an unverified email: %s, signed in as %+v", provider, at, x.me().User)
		}
	}

	// Saying no at the provider signs nobody in.
	x := newBrowser(t, o.srv.URL)
	p.Seat(logintest.Person{})
	if at := x.signIn("google", "/"); at.Fragment != "signin=cancelled" || x.me().User != nil {
		t.Errorf("cancelled sign-in: %s", at)
	}
	// Nor does a callback for a sign-in this browser did not start, even with a code the provider
	// issued: that would be a link that signs a victim in as whoever sent it.
	p.Seat(bob)
	hop := func(c *http.Client, from string) string {
		t.Helper()
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		defer func() { c.CheckRedirect = nil }()
		resp, err := c.Get(from)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.Header.Get("Location")
	}
	attacker := newBrowser(t, o.srv.URL)
	callback := hop(attacker.c, hop(attacker.c, o.srv.URL+"/auth/github/start")) // Bob's own, unfinished
	hop(x.c, o.srv.URL+"/auth/github/start")                                     // the victim has a sign-in under way too
	resp, err := x.c.Get(callback)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Request.URL.Fragment != "signin=failed" || x.me().User != nil {
		t.Errorf("a callback from someone else's sign-in: %s, signed in as %+v", resp.Request.URL, x.me().User)
	}

	if code := b.call("DELETE", "session", true, nil, nil); code != http.StatusNoContent || b.me().User != nil {
		t.Errorf("sign out: %d, still %+v", code, b.me().User)
	}
}

func TestAPersonStartsAnOrgAndInvitesPeople(t *testing.T) {
	o, p := newAccounts(t)
	a, adaUser := signInAs(t, o, p, ada)
	for name, want := range map[string]int{"Bad Name": http.StatusBadRequest, "acme": http.StatusConflict, "lab": http.StatusCreated} {
		if code := a.call("POST", "orgs", true, map[string]string{"name": name}, nil); code != want {
			t.Fatalf("create org %q: %d, want %d", name, code, want)
		}
	}
	if code := a.call("POST", "orgs", false, map[string]string{"name": "sneaky"}, nil); code != http.StatusForbidden {
		t.Fatalf("create org without the dashboard header: %d", code)
	}
	if orgs := a.me().Orgs; len(orgs) != 1 || orgs[0] != (OrgRole{ID: "lab", Role: "owner", Name: "lab"}) {
		t.Fatalf("Ada's orgs = %+v", orgs)
	}

	// Nobody outside the org sees it.
	b, bobUser := signInAs(t, o, p, bob)
	if code := b.call("GET", "state?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("an outsider read the org: %d", code)
	}

	var inv struct {
		URL     string    `json:"url"`
		Expires time.Time `json:"expires"`
	}
	if code := a.call("POST", "people/invite?org=lab", true, nil, &inv); code != http.StatusCreated || !strings.HasPrefix(inv.URL, o.srv.URL+"/join/") || time.Until(inv.Expires) < 6*24*time.Hour {
		t.Fatalf("invite: %d %+v", code, inv)
	}
	link := path.Base(inv.URL)
	var joined struct {
		Org    string `json:"org"`
		Member bool   `json:"member"`
	}
	// The link says where it leads before the person decides.
	if code := b.call("GET", "join/"+link, true, nil, &joined); code != http.StatusOK || joined.Org != "lab" || joined.Member {
		t.Fatalf("looking at the invite: %d %+v", code, joined)
	}
	if code := b.call("POST", "join/"+link, true, nil, &joined); code != http.StatusOK || !joined.Member {
		t.Fatalf("joining: %d %+v", code, joined)
	}
	// It brings in one person: Bob used it.
	m, _ := signInAs(t, o, p, mallory)
	if code := m.call("POST", "join/"+link, true, nil, nil); code != http.StatusGone || len(m.me().Orgs) != 0 {
		t.Fatalf("a second person joining with the link: %d", code)
	}
	var st webState
	if code := b.call("GET", "state?org=lab", true, nil, &st); code != http.StatusOK || st.Role != "member" || len(st.People) != 2 || st.People[0].ID != adaUser.ID || st.People[0].Role != "owner" {
		t.Fatalf("Bob's view of lab: %d %+v", code, st)
	}
	// It admits people, not machines.
	if _, err := pool.Join(context.Background(), nil, o.srv.URL, link, "sneaky"); err == nil {
		t.Fatal("a machine joined with a link for people")
	}

	// Only an owner removes people, and never an owner.
	if code := b.call("DELETE", "people/"+adaUser.ID+"?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member removed the owner: %d", code)
	}
	if code := a.call("DELETE", "people/"+adaUser.ID+"?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("the owner removed themselves: %d", code)
	}
	if code := a.call("DELETE", "people/"+bobUser.ID+"?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("the owner removing Bob: %d", code)
	}
	if code := b.call("GET", "state?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob still reads lab after removal: %d", code)
	}

	var late struct {
		URL string `json:"url"`
	}
	a.call("POST", "people/invite?org=lab", true, nil, &late)
	if _, err := o.server.store.db.Exec(`UPDATE invites SET expires = ?`, time.Now().Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var refused struct {
		Error pool.Error `json:"error"`
	}
	if code := b.call("POST", "join/"+path.Base(late.URL), true, nil, &refused); code != http.StatusGone || refused.Error.Code != "expired" {
		t.Fatalf("joining with an expired link: %d %+v", code, refused)
	}

	// A person makes a few orgs an hour; names that made nothing did not count.
	last := http.StatusCreated
	for i := 1; i < signupLimit+1 && last == http.StatusCreated; i++ {
		last = a.call("POST", "orgs", true, map[string]string{"name": "lab-" + string(rune('a'+i))}, nil)
	}
	if last != http.StatusTooManyRequests || len(a.me().Orgs) != signupLimit {
		t.Fatalf("org creation was not limited to %d: last %d, %d orgs", signupLimit, last, len(a.me().Orgs))
	}
}

func TestAMachineJoinsWhenAPersonApprovesIt(t *testing.T) {
	o, p := newAccounts(t)
	ctx := context.Background()
	a, _ := signInAs(t, o, p, ada)
	if code := a.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("create org: %d", code)
	}
	decide := func(b *browser, code, org string, approve bool) int {
		return b.call("POST", "device", true, map[string]any{"code": code, "org": org, "approve": approve}, nil)
	}
	expired := func(err error) bool {
		var perr *pool.Error
		return errors.As(err, &perr) && perr.Code == "expired"
	}

	req, err := pool.StartDevice(ctx, nil, o.srv.URL, pool.DeviceAsk{Machine: "mini"})
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$`).MatchString(req.Code) || req.URL != o.srv.URL+"/device?code="+req.Code {
		t.Fatalf("request = %+v", req)
	}
	if _, ok, err := pool.PollDevice(ctx, nil, o.srv.URL, req.Poll); ok || err != nil {
		t.Fatalf("poll before anyone approved: %v %v", ok, err)
	}

	// The page shows which machine is asking, however the code is typed; only someone signed in sees it.
	var asking struct {
		Machine string `json:"machine"`
	}
	typed := strings.ToLower(strings.ReplaceAll(req.Code, "-", " "))
	if code := a.call("GET", "device?code="+url.QueryEscape(typed), true, nil, &asking); code != http.StatusOK || asking.Machine != "mini" {
		t.Fatalf("looking up the code: %d %+v", code, asking)
	}
	if code := decide(newBrowser(t, o.srv.URL), req.Code, "lab", true); code != http.StatusUnauthorized {
		t.Fatalf("approval by nobody: %d", code)
	}
	// A person approves machines into their own orgs only.
	if code := decide(a, req.Code, "acme", true); code != http.StatusForbidden {
		t.Fatalf("approval into an org Ada is not in: %d", code)
	}
	if code := decide(a, req.Code, "lab", true); code != http.StatusOK {
		t.Fatalf("approval: %d", code)
	}
	m, ok, err := pool.PollDevice(ctx, nil, o.srv.URL, req.Poll)
	if err != nil || !ok || m.Org != "lab" || m.Machine != "mini" {
		t.Fatalf("poll after approval: %+v %v %v", m, ok, err)
	}
	if _, err := (pool.Client{Membership: m}).List(ctx, pool.Selector{}); err != nil {
		t.Fatalf("the approved machine's credential: %v", err)
	}
	// The credential is handed over once, and the code is spent.
	if _, _, err := pool.PollDevice(ctx, nil, o.srv.URL, req.Poll); !expired(err) {
		t.Fatalf("second poll: %v", err)
	}
	if code := decide(a, req.Code, "lab", true); code != http.StatusGone {
		t.Fatalf("approving a spent code: %d", code)
	}
	var st webState
	if code := a.call("GET", "state?org=lab", true, nil, &st); code != http.StatusOK || len(st.Machines) != 1 || st.Machines[0].AddedBy != "Ada Lovelace" {
		t.Fatalf("lab after the machine joined: %d %+v", code, st.Machines)
	}

	// A name already in the org is refused while the person can still pick another org or cancel.
	again, err := pool.StartDevice(ctx, nil, o.srv.URL, pool.DeviceAsk{Machine: "mini"})
	if err != nil {
		t.Fatal(err)
	}
	if code := decide(a, again.Code, "lab", true); code != http.StatusConflict {
		t.Fatalf("approving a second machine named mini: %d", code)
	}
	if code := decide(a, again.Code, "", false); code != http.StatusNoContent {
		t.Fatalf("cancel: %d", code)
	}
	if _, _, err := pool.PollDevice(ctx, nil, o.srv.URL, again.Poll); !expired(err) {
		t.Fatalf("poll after a cancel: %v", err)
	}
	// So is a name another machine was just approved under, before either has collected. And once a
	// request is approved, cancelling it says it is too late rather than that it worked.
	first, err := pool.StartDevice(ctx, nil, o.srv.URL, pool.DeviceAsk{Machine: "twin"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := pool.StartDevice(ctx, nil, o.srv.URL, pool.DeviceAsk{Machine: "twin"})
	if err != nil {
		t.Fatal(err)
	}
	if code := decide(a, first.Code, "lab", true); code != http.StatusOK {
		t.Fatalf("approving the first twin: %d", code)
	}
	if code := decide(a, second.Code, "lab", true); code != http.StatusConflict {
		t.Fatalf("approving the second twin: %d", code)
	}
	if code := decide(a, first.Code, "", false); code != http.StatusGone {
		t.Fatalf("cancelling an approved request: %d", code)
	}
	if _, ok, err := pool.PollDevice(ctx, nil, o.srv.URL, first.Poll); !ok || err != nil {
		t.Fatalf("the first twin collecting: %v %v", ok, err)
	}

	// An approval in a request's last moments still reaches the machine.
	tight, err := pool.StartDevice(ctx, nil, o.srv.URL, pool.DeviceAsk{Machine: "close-call"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.server.store.db.Exec(`UPDATE device_codes SET expires = ?`, time.Now().Add(time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if code := decide(a, tight.Code, "lab", true); code != http.StatusOK {
		t.Fatalf("approving just in time: %d", code)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, ok, err := pool.PollDevice(ctx, nil, o.srv.URL, tight.Poll); !ok || err != nil {
		t.Fatalf("poll after an approval just in time: %v %v", ok, err)
	}

	late, err := pool.StartDevice(ctx, nil, o.srv.URL, pool.DeviceAsk{Machine: "late"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.server.store.db.Exec(`UPDATE device_codes SET expires = ?`, time.Now().Add(-time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if code := decide(a, late.Code, "lab", true); code != http.StatusGone {
		t.Fatalf("approving after ten minutes: %d", code)
	}
	if _, _, err := pool.PollDevice(ctx, nil, o.srv.URL, late.Poll); !expired(err) {
		t.Fatalf("poll after ten minutes: %v", err)
	}
}

// An org started from a machine has no people in it. `cdrop web` on one of its machines is how
// they get in: the first is its owner.
func TestAnOrgStartedFromAMachineGetsItsPeopleThroughIt(t *testing.T) {
	o, p := newAccounts(t)
	ctx := context.Background()
	laptop := o.join(&fakeMachine{name: "laptop"})
	for i, who := range []logintest.Person{ada, bob} {
		link, err := laptop.WebLogin(ctx)
		if err != nil || !strings.HasPrefix(link, o.srv.URL+"/join/") {
			t.Fatalf("web link: %q %v", link, err)
		}
		b, _ := signInAs(t, o, p, who)
		if code := b.call("POST", "join/"+path.Base(link), true, nil, nil); code != http.StatusOK {
			t.Fatalf("%s joining through the machine: %d", who.Name, code)
		}
		want := OrgRole{ID: "acme", Role: []string{"owner", "member"}[i], Name: "acme"}
		if orgs := b.me().Orgs; len(orgs) != 1 || orgs[0] != want {
			t.Fatalf("%s's orgs = %+v, want %+v", who.Name, orgs, want)
		}
		// The link is printed in a terminal, so it brings in one person and no more.
		m, _ := signInAs(t, o, p, mallory)
		if code := m.call("POST", "join/"+path.Base(link), true, nil, nil); code != http.StatusGone || len(m.me().Orgs) != 0 {
			t.Fatalf("the link %s used worked again: %d, orgs %+v", who.Name, code, m.me().Orgs)
		}
	}
	// Opened by someone already in the org, it is used up just the same.
	link, err := laptop.WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := signInAs(t, o, p, bob)
	var seen struct {
		Member bool `json:"member"`
	}
	if code := b.call("GET", "join/"+path.Base(link), true, nil, &seen); code != http.StatusOK || !seen.Member {
		t.Fatalf("a member opening the link: %d %+v", code, seen)
	}
	if code := b.call("GET", "join/"+path.Base(link), true, nil, nil); code != http.StatusGone {
		t.Fatalf("the link after a member opened it: %d", code)
	}
	// And it does not wait around: ten minutes.
	if link, err = laptop.WebLogin(ctx); err != nil {
		t.Fatal(err)
	}
	var expires int64
	if err := o.server.store.db.QueryRow(`SELECT max(expires) FROM invites`).Scan(&expires); err != nil || time.Until(time.UnixMilli(expires)) > webJoinTTL {
		t.Fatalf("the link lasts until %v: %v", time.UnixMilli(expires), err)
	}
}

// A machine nobody added, like an org's first from before people signed in, is nobody's, so letting
// its owner's machines start agents lets none in. A member who opens `cdrop web` on it says whether
// it is theirs; then their other machines start agents there.
func TestAMemberMakesAMachineNobodyAddedTheirs(t *testing.T) {
	o, p := newAccounts(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	joinStarting := func(name string) (*startingMachine, pool.Client) {
		m, err := pool.Join(ctx, nil, o.srv.URL, o.token, name)
		if err != nil {
			t.Fatal(err)
		}
		local := &startingMachine{fakeMachine: &fakeMachine{name: name}}
		mine := []string{pool.StartMine}
		go pool.Daemon{Membership: m, Local: pool.Shared{Local: local, All: true, Machine: name, AllowStart: mine}, AllowStart: mine, ScanEvery: 20 * time.Millisecond}.Run(ctx)
		return local, pool.Client{Membership: m}
	}
	mini, miniClient := joinStarting("mini")
	_, spareClient := joinStarting("spare")
	laptop := o.join(&fakeMachine{name: "laptop"})
	link, err := laptop.WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := signInAs(t, o, p, ada)
	if code := b.call("POST", "join/"+path.Base(link), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada joining through her laptop: %d", code)
	}

	// The refusal says what to do about it.
	var perr *pool.Error
	waitFor(t, "mini to connect", func() bool {
		_, err = laptop.Start(ctx, pool.StartRequest{Machine: "mini", Kind: "claude"})
		return !errors.As(err, &perr) || perr.Code != "offline"
	})
	if perr == nil || perr.Code != "forbidden" || !strings.Contains(perr.Message, "run `cdrop web` on it") {
		t.Fatalf("starting on a machine nobody added: %v", err)
	}

	// Ada is asked, and the link waits for her answer.
	var seen struct {
		Member bool   `json:"member"`
		Claim  string `json:"claim"`
	}
	if link, err = miniClient.WebLogin(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if code := b.call("GET", "join/"+path.Base(link), true, nil, &seen); code != http.StatusOK || !seen.Member || seen.Claim != "mini" {
			t.Fatalf("Ada opening the mini's link: %d %+v", code, seen)
		}
	}
	if code := b.call("POST", "join/"+path.Base(link), true, map[string]bool{"claim": true}, nil); code != http.StatusOK {
		t.Fatalf("Ada saying the mini is hers: %d", code)
	}
	if !o.server.store.SameOwner("acme", "laptop", "mini") {
		t.Fatal("the mini and the laptop are not one person's")
	}
	if code := b.call("GET", "join/"+path.Base(link), true, nil, nil); code != http.StatusGone {
		t.Fatalf("the link after Ada answered: %d", code)
	}
	if _, err := laptop.Start(ctx, pool.StartRequest{Machine: "mini", Kind: "claude"}); err != nil || mini.starts() != 1 {
		t.Fatalf("starting on Ada's mini: %v", err)
	}
	var page struct {
		Events []Event `json:"events"`
	}
	b.call("GET", "activity?org=acme", true, nil, &page)
	if !slices.ContainsFunc(page.Events, func(e Event) bool { return e.Event == evMachineClaimed && e.Target == "mini" }) {
		t.Fatalf("the activity log does not say Ada made the mini hers: %+v", page.Events)
	}

	// A machine someone added is not offered again.
	if link, err = miniClient.WebLogin(ctx); err != nil {
		t.Fatal(err)
	}
	seen.Claim = ""
	if code := b.call("GET", "join/"+path.Base(link), true, nil, &seen); code != http.StatusOK || seen.Claim != "" {
		t.Fatalf("opening a link from a machine with an owner: %d %+v", code, seen)
	}

	// Saying no uses the link up and leaves the machine nobody's.
	if link, err = spareClient.WebLogin(ctx); err != nil {
		t.Fatal(err)
	}
	if code := b.call("POST", "join/"+path.Base(link), true, map[string]bool{"claim": false}, nil); code != http.StatusOK {
		t.Fatalf("Ada saying the spare is not hers: %d", code)
	}
	if owner := o.server.store.Owner("acme", "spare"); owner != "" {
		t.Fatalf("the spare is %q's", owner)
	}
	if code := b.call("GET", "join/"+path.Base(link), true, nil, nil); code != http.StatusGone {
		t.Fatalf("the spare's link after Ada answered: %d", code)
	}

	// Someone else's claim may land between the question and the answer: hers is refused, and the
	// link is left for her to open again.
	if link, err = spareClient.WebLogin(ctx); err != nil {
		t.Fatal(err)
	}
	if code := b.call("GET", "join/"+path.Base(link), true, nil, &seen); code != http.StatusOK || seen.Claim != "spare" {
		t.Fatalf("Ada opening the spare's link: %d %+v", code, seen)
	}
	if _, err := o.server.store.db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', 'spare', 'u_someone')`); err != nil {
		t.Fatal(err)
	}
	if code := b.call("POST", "join/"+path.Base(link), true, map[string]bool{"claim": true}, nil); code != http.StatusConflict {
		t.Fatalf("Ada claiming a spare someone else took: %d", code)
	}
	if owner := o.server.store.Owner("acme", "spare"); owner != "u_someone" {
		t.Fatalf("the spare is %q's", owner)
	}
	seen.Claim = ""
	if code := b.call("GET", "join/"+path.Base(link), true, nil, &seen); code != http.StatusOK || seen.Claim != "" {
		t.Fatalf("the spare's link after the refused claim: %d %+v", code, seen)
	}
}

func TestAServerWithoutSignInHasNoAccounts(t *testing.T) {
	o := newOrg(t)
	ctx := context.Background()
	b := newBrowser(t, o.srv.URL)
	if me := b.me(); len(me.Logins) != 0 {
		t.Fatalf("logins = %v", me.Logins)
	}
	if at := b.signIn("github", "/"); at.Path != "/auth/github/start" {
		t.Fatalf("GitHub sign-in led to %s", at)
	}
	var perr *pool.Error
	if _, err := pool.StartDevice(ctx, nil, o.srv.URL, pool.DeviceAsk{Machine: "mini"}); !errors.As(err, &perr) || perr.Code != "unsupported" {
		t.Fatalf("asking for approval in the browser: %v", err)
	}
	// A machine's session opens its org's dashboard, and is no person.
	link, err := o.join(&fakeMachine{name: "laptop"}).WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if code := b.call("POST", "session", true, map[string]string{"token": strings.TrimPrefix(link, o.srv.URL+"/#login=")}, nil); code != http.StatusOK {
		t.Fatalf("sign-in from the machine: %d", code)
	}
	if me := b.me(); me.User != nil || me.Machine != "laptop" || len(me.Orgs) != 1 || me.Orgs[0].ID != "acme" {
		t.Fatalf("the machine's session: %+v", me)
	}
	if code := b.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusForbidden {
		t.Fatalf("a machine's session made an org: %d", code)
	}
}

// anyHost lets the browser reach names under .test, which resolve nowhere, at this machine: a test's
// one server under a third name, beside 127.0.0.1 and localhost.
func (b *browser) anyHost() *browser {
	b.c.Transport = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if host, port, err := net.SplitHostPort(addr); err == nil && strings.HasSuffix(host, ".test") {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	return b
}

// TestADashboardThatMovedKeepsItsOldHost moves the dashboard to a new host on a server people already
// use. The old host goes on serving it, so nobody is signed out and nothing redirects in a circle;
// signing in, and every link the server hands out, is at the new host; and what integrations were
// registered with stays where it was.
func TestADashboardThatMovedKeepsItsOldHost(t *testing.T) {
	ext := newFakeExt("tracker", "Tracker")
	o, p := newAccounts(t, ext)
	base := o.srv.URL
	old := strings.Replace(base, "127.0.0.1", "localhost", 1)
	moved := strings.Replace(base, "127.0.0.1", "console.test", 1)
	o.server.PublicURL = base
	o.server.ConsoleURL = old
	ada1 := newBrowser(t, old).anyHost()
	p.Seat(ada)
	if at := ada1.signIn("github", "/"); at.String() != old+"/" || ada1.me().User == nil {
		t.Fatalf("sign-in before the move came back to %s", at)
	}
	if code := ada1.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("create org: %d", code)
	}
	page := func(b *browser, at string) (int, *url.URL) {
		t.Helper()
		resp, err := b.c.Get(at)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Request.URL
	}

	// A host the server was not told about is no dashboard.
	if code, _ := page(ada1, moved+"/new"); code != http.StatusNotFound {
		t.Fatalf("the new host before the move: %d", code)
	}
	o.server.ConsoleURL, o.server.OldConsoleURL = moved, old

	// Ada is still signed in where she was, and its pages are served there, not sent on.
	if me := ada1.me(); me.User == nil || me.User.Name != ada.Name {
		t.Fatalf("the move signed Ada out of the old host: %+v", me)
	}
	for _, path := range []string{"/", "/new", "/approve?code=ABCD-EFGH"} {
		if code, at := page(ada1, old+path); code != http.StatusOK || at.String() != old+path {
			t.Errorf("%s on the old host: %d at %s", path, code, at)
		}
	}
	// The links the server hands out open the new host.
	var inv struct {
		URL string `json:"url"`
	}
	if ada1.call("POST", "people/invite?org=lab", true, nil, &inv); !strings.HasPrefix(inv.URL, moved+"/join/") {
		t.Errorf("people invite from the old host: %s", inv.URL)
	}

	// Signing in from the old host happens on the new one, with either provider, and the session is
	// the new host's alone: the old host of that browser stays signed out.
	for _, provider := range []string{"github", "google"} {
		bob1 := newBrowser(t, old).anyHost()
		p.Seat(bob)
		if at := bob1.signIn(provider, "/new"); at.String() != moved+"/new" {
			t.Fatalf("%s sign-in from the old host came back to %s", provider, at)
		}
		if bob1.me().User != nil {
			t.Errorf("%s sign-in on the new host signed the old one in too", provider)
		}
		bob1.base = moved
		if me := bob1.me(); me.User == nil || me.User.Name != bob.Name {
			t.Errorf("%s sign-in from the old host made no session on the new one: %+v", provider, me)
		}
	}
	// A sign-in whose state cookie is another host's finishes nothing.
	stray := newBrowser(t, moved).anyHost()
	if _, at := page(stray, moved+"/auth/github/callback?code=c&state=s"); at.Fragment != "signin=failed" || stray.me().User != nil {
		t.Errorf("a callback with no state cookie ended at %s", at)
	}

	// Connecting an integration comes back to the host the owner clicked on: the old one for Ada's old
	// session, the new one for a session there.
	callback := base + "/v1/tracker/oauth"
	connect := func(b *browser, host string) {
		t.Helper()
		code, at := clickConnect(t, b, "lab", "tracker")
		state := at.Query().Get("state")
		if code != http.StatusOK {
			t.Fatalf("Connect on %s: %d", host, code)
		}
		// The same click, finished in a browser signed in on the other host only, connects nothing.
		other := newBrowser(t, moved).anyHost()
		if end := providerReturns(t, other, callback, url.Values{"code": {"c1"}, "state": {state}}); end.Fragment != "connections/tracker=expired" {
			t.Fatalf("another browser finishing a Connect from %s ended at %s", host, end)
		}
		_, at = clickConnect(t, b, "lab", "tracker")
		end := providerReturns(t, b, callback, url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}})
		if end.String() != host+"/?org=lab#connections/tracker=connected" {
			t.Fatalf("Connect on %s came back to %s", host, end)
		}
	}
	connect(ada1, old)
	ada2 := newBrowser(t, moved).anyHost()
	p.Seat(ada)
	if at := ada2.signIn("github", "/"); at.String() != moved+"/" {
		t.Fatalf("Ada signing in on the new host: %s", at)
	}
	connect(ada2, moved)

	// Integrations are told the origin they were registered with, while people are shown the new one.
	o.server.PublicURL, o.server.CallbackURL = "https://new.example", base
	if got := ext.host.PublicURL(); got != base {
		t.Errorf("an extension's callbacks moved to %s", got)
	}
	resp, err := http.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	home, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(home), "curl -fsSL https://new.example/install.sh | bash") || !strings.Contains(string(home), `href="`+moved+`/"`) {
		t.Errorf("the home page does not show the new names:\n%s", home)
	}

	// Moving back is the same two settings the other way round: the first host is the console again,
	// and Ada's session there never stopped.
	o.server.ConsoleURL, o.server.OldConsoleURL = old, moved
	if me := ada1.me(); me.User == nil {
		t.Error("moving back signed Ada out")
	}
	bob2 := newBrowser(t, moved).anyHost()
	p.Seat(bob)
	if at := bob2.signIn("github", "/"); at.String() != old+"/" {
		t.Errorf("sign-in after moving back came back to %s", at)
	}
}

// TestTheConsoleCanHaveAHostOfItsOwn serves the dashboard at one host and the home page and API at
// another: here the same server as localhost and as 127.0.0.1.
func TestTheConsoleCanHaveAHostOfItsOwn(t *testing.T) {
	o, p := newAccounts(t)
	ctx := context.Background()
	base := o.srv.URL
	console := strings.Replace(base, "127.0.0.1", "localhost", 1)
	o.server.ConsoleURL = console
	policy := ""
	get := func(url string) (int, string) {
		t.Helper()
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		policy = resp.Header.Get("Content-Security-Policy")
		return resp.StatusCode, string(body)
	}

	// The base host has the home page, which sends people to the console, and the files it uses.
	code, home := get(base + "/")
	if code != http.StatusOK || !strings.Contains(home, `href="`+console+`/"`) || !strings.Contains(home, "/install.sh | bash &amp;&amp; cdrop setup --server "+base+"<") || !strings.Contains(home, "Read "+base+"/agents.md and follow it.") ||
		!strings.Contains(home, "curl -fsSL "+base+"/install.sh | bash") {
		t.Fatalf("home page: %d\n%s", code, home)
	}
	// What the home page has an agent read names this server in every command, and leaves nothing unfilled.
	if code, guide := get(base + "/agents.md"); code != http.StatusOK || !strings.Contains(guide, "curl -fsSL "+base+"/install.sh | bash") ||
		!strings.Contains(guide, "cdrop setup --server "+base+" --join --yes") || strings.Contains(guide, "{{") {
		t.Errorf("agents.md: %d\n%s", code, guide)
	}
	get(base + "/")
	// Only the home page may ask GitHub for the repository's stars; the console reaches this server alone.
	if !strings.Contains(policy, "connect-src 'self' https://api.github.com;") {
		t.Errorf("the home page's policy does not let it read the star count: %s", policy)
	}
	if get(console + "/"); !strings.Contains(policy, "connect-src 'self';") {
		t.Errorf("the console's policy reaches past this server: %s", policy)
	}
	// What it says to pipe into bash is the installer itself: no redirect, which curl without -L
	// would print instead of following.
	resp, err := http.Get(base + "/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	script, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want, err := os.ReadFile("../../cli/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Request.URL.String() != base+"/install.sh" || string(script) != string(want) ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("GET /install.sh: %d from %s, %s, %d bytes", resp.StatusCode, resp.Request.URL, resp.Header.Get("Content-Type"), len(script))
	}
	for _, m := range regexp.MustCompile(`["(](/[a-z0-9./-]+\.(?:css|js|svg|png|woff2))[")]`).FindAllStringSubmatch(home, -1) {
		if code, _ := get(base + m[1]); code != http.StatusOK {
			t.Errorf("the home page's %s: %d", m[1], code)
		}
	}
	// The dashboard is only on the console.
	for _, path := range []string{"/new", "/join/cdv_x", "/auth/github/start"} {
		if code, _ := get(base + path); code != http.StatusNotFound {
			t.Errorf("%s on the base host: %d", path, code)
		}
	}
	if code := newBrowser(t, base).call("GET", "me", true, nil, nil); code != http.StatusNotFound {
		t.Errorf("the dashboard's API on the base host: %d", code)
	}
	if code, page := get(console + "/"); code != http.StatusOK || !strings.Contains(page, `src="/app.js"`) {
		t.Fatalf("the console's front page: %d", code)
	}

	// Signing in happens on the console, and comes back to it.
	b := newBrowser(t, console)
	p.Seat(ada)
	if at := b.signIn("github", "/new"); at.String() != console+"/new" || b.me().User == nil {
		t.Fatalf("sign-in on the console came back to %s", at)
	}

	// Every link the server hands out opens the console; machines keep using the base URL.
	if code := b.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("create org: %d", code)
	}
	var inv struct {
		URL string `json:"url"`
	}
	if b.call("POST", "people/invite?org=lab", true, nil, &inv); !strings.HasPrefix(inv.URL, console+"/join/") {
		t.Errorf("people invite: %s", inv.URL)
	}
	if req, err := pool.StartDevice(ctx, nil, base, pool.DeviceAsk{Machine: "mini"}); err != nil || req.URL != console+"/device?code="+req.Code {
		t.Errorf("device approval link: %+v %v", req, err)
	}
	if link, err := o.join(&fakeMachine{name: "laptop"}).WebLogin(ctx); err != nil || !strings.HasPrefix(link, console+"/join/") {
		t.Errorf("cdrop web link: %q %v", link, err)
	}
}

func TestSignupCommit(t *testing.T) {
	s := newOrg(t).server.store
	// A session collision rolls back the signup, including its retry.
	if _, _, err := s.signIn("github", bob.ID, bob.Email, bob.Name, "taken"); err != nil {
		t.Fatal(err)
	}
	if _, created, err := s.signIn("github", ada.ID, ada.Email, ada.Name, "taken"); err == nil || created {
		t.Fatal("failed session reported as signup")
	}
	const n = 12
	results := make(chan bool, n)
	for range n {
		go func() {
			_, created, err := s.signIn("github", ada.ID, ada.Email, ada.Name, "cdu_"+secret())
			if err != nil {
				t.Error(err)
			}
			results <- created
		}()
	}
	count := 0
	for range n {
		if <-results {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d signups", count)
	}
	t.Logf("%d concurrent sign-ins: %d committed signup", n, count)
	if _, err := s.db.Exec(`INSERT INTO users VALUES (?, ?, ?, ?)`, "placeholder", mallory.Email, mallory.Name, now()); err != nil {
		t.Fatal(err)
	}
	if _, created, err := s.signIn("github", mallory.ID, mallory.Email, mallory.Name, "new"); err != nil || created {
		t.Fatalf("existing placeholder: signup=%v err=%v", created, err)
	}
	t.Log("Existing placeholder: not a signup")
}
