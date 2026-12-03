package orgserver

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/api"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
)

// lab is org lab on a server where people sign in: Ada owns it and Bob is a member.
type lab struct {
	*org
	p        *logintest.Provider
	ada, bob *browser
}

func newLab(t *testing.T, exts ...extensions.Extension) lab {
	t.Helper()
	o, p := newAccounts(t, exts...)
	a, _ := signInAs(t, o, p, ada)
	if code := a.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("create lab: %d", code)
	}
	var link struct {
		URL string `json:"url"`
	}
	a.call("POST", "people/invite?org=lab", true, nil, &link)
	b, _ := signInAs(t, o, p, bob)
	if code := b.call("POST", "join/"+path.Base(link.URL), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Bob joining lab: %d", code)
	}
	return lab{o, p, a, b}
}

// invite makes an invite for one machine in the console, as the person b is signed in as.
func (l lab) invite(b *browser) string {
	l.t.Helper()
	var inv pool.Invite
	if code := b.call("POST", "invite?org=lab", true, nil, &inv); code != http.StatusCreated {
		l.t.Fatalf("invite: %d", code)
	}
	return inv.Token
}

// daemon is a machine in the org with its daemon running; done gets what the daemon's Run returned.
type daemon struct {
	pool.Client
	done chan error
}

// add joins a machine with an invite and runs its daemon, accepting messages as accept says.
func (o *org) add(token string, local *fakeMachine, accept string) daemon {
	o.t.Helper()
	m, err := pool.Join(context.Background(), nil, o.srv.URL, token, local.name)
	if err != nil {
		o.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	o.cancel = append(o.cancel, cancel)
	d := daemon{pool.Client{Membership: m}, make(chan error, 1)}
	shared := pool.Shared{Local: local, All: true, Machine: local.name, Accept: accept}
	go func() {
		d.done <- (pool.Daemon{Membership: m, Local: shared, Accept: accept, ScanEvery: 20 * time.Millisecond}).Run(ctx)
	}()
	return d
}

func (l lab) state(b *browser) webState {
	l.t.Helper()
	var st webState
	if code := b.call("GET", "state?org=lab", true, nil, &st); code != http.StatusOK {
		l.t.Fatalf("state: %d", code)
	}
	return st
}

func TestOwnersSeeAndRevokeInvitesNobodyUsed(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	unused := l.invite(l.bob)
	used := l.invite(l.bob)
	l.add(used, &fakeMachine{name: "bobbox"}, pool.AcceptOrg)
	var link struct {
		URL string `json:"url"`
	}
	l.ada.call("POST", "people/invite?org=lab", true, nil, &link)

	st := l.state(l.ada)
	if len(st.Invites) != 2 || st.Invites[0].Kind != "person" || st.Invites[0].By != "Ada Lovelace" || st.Invites[1].Kind != "machine" || st.Invites[1].By != "Bob" {
		t.Fatalf("pending invites = %+v", st.Invites)
	}
	if mine := l.state(l.bob); mine.Invites != nil {
		t.Fatalf("a member sees invites: %+v", mine.Invites)
	}
	machineInvite := st.Invites[1].ID
	if code := l.bob.call("DELETE", "invites/"+machineInvite+"?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member revoking: %d", code)
	}
	if code := l.ada.call("DELETE", "invites/"+machineInvite+"?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("revoking: %d", code)
	}
	if _, err := pool.Join(ctx, nil, l.srv.URL, unused, "late"); err == nil || !strings.Contains(err.Error(), "this invite was revoked") {
		t.Fatalf("join with a revoked invite: %v", err)
	}
	if code := l.ada.call("DELETE", "invites/"+machineInvite+"?org=lab", true, nil, nil); code != http.StatusGone {
		t.Fatalf("revoking twice: %d", code)
	}
	if st := l.state(l.ada); len(st.Invites) != 1 || st.Invites[0].Kind != "person" {
		t.Fatalf("pending invites after the revoke = %+v", st.Invites)
	}
}

func TestTheApprovalPageShowsWhereARequestCameFrom(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	// Behind one proxy: the server takes the address it appended, never one the client wrote.
	l.server.ClientIP = func(r *http.Request) string { return api.ClientIP(r, 1) }
	from := func(ip string) *http.Client {
		return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("X-Forwarded-For", "10.9.9.9, "+ip)
			return http.DefaultTransport.RoundTrip(r)
		})}
	}
	look := func(code string) (webDevice, int) {
		var d webDevice
		status := l.ada.call("GET", "device?code="+code, true, nil, &d)
		return d, status
	}

	far, err := pool.StartDevice(ctx, from("203.0.113.7"), l.srv.URL, pool.DeviceAsk{Machine: "mini", OS: "macOS arm64", Version: "v0.9.1\x1b[2J"})
	if err != nil {
		t.Fatal(err)
	}
	d, status := look(far.Code)
	if status != http.StatusOK || d.Machine != "mini" || d.IP != "203.0.113.7" || d.OS != "macOS arm64" || d.Version != "v0.9.1[2J" || !d.OtherNetwork {
		t.Fatalf("a request from another network: %d %+v", status, d)
	}
	if age := time.Since(time.UnixMilli(d.Requested)); age < 0 || age > time.Minute {
		t.Fatalf("requested %v ago", age)
	}
	// Ada's browser has no proxy entry, so the server sees it at the proxy's own address.
	near, err := pool.StartDevice(ctx, nil, l.srv.URL, pool.DeviceAsk{Machine: "desk"})
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := look(near.Code); d.IP == "" || d.OtherNetwork {
		t.Fatalf("a request from Ada's own network: %+v", d)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRemovingAMachineRevokesItAndStopsItsDaemon(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	bobbox := l.add(l.invite(l.bob), &fakeMachine{name: "bobbox"}, pool.AcceptOrg)
	fromLaptop, err := laptop.Invite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both online", func() bool {
		st := l.state(l.ada)
		return len(st.Machines) == 2 && st.Machines[0].Online && st.Machines[1].Online
	})
	if st := l.state(l.ada); st.Machines[0].AddedBy != "Bob" || st.Machines[1].AddedBy != "Ada Lovelace" {
		t.Fatalf("who added the machines: %+v", st.Machines)
	}

	// A member removes only the machines they added.
	if code := l.bob.call("DELETE", "machines/laptop?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob removing Ada's machine: %d", code)
	}
	if code := l.bob.call("DELETE", "machines/bobbox?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("Bob removing his own: %d", code)
	}
	// An owner removes any.
	if code := l.ada.call("DELETE", "machines/laptop?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("Ada removing laptop: %d", code)
	}
	for name, d := range map[string]daemon{"laptop": laptop, "bobbox": bobbox} {
		select {
		case err := <-d.done:
			var removed *pool.RemovedError
			if !errors.As(err, &removed) || !errors.Is(err, pool.ErrRevoked) {
				t.Fatalf("%s's daemon stopped with %v", name, err)
			}
			if want := map[string]string{"laptop": "Ada Lovelace removed it", "bobbox": "Bob removed it"}[name]; removed.Reason != want {
				t.Errorf("%s's daemon was told %q", name, removed.Reason)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s's daemon kept running after its machine was removed", name)
		}
		if _, err := d.List(ctx, pool.Selector{}); code(err) != "unauthorized" {
			t.Fatalf("%s's credential after removal: %v", name, err)
		}
	}
	if st := l.state(l.ada); len(st.Machines) != 0 {
		t.Fatalf("machines after removal: %+v", st.Machines)
	}
	// An invite the removed machine made, and nobody used, goes with it.
	if _, err := pool.Join(ctx, nil, l.srv.URL, fromLaptop.Token, "late"); err == nil || !strings.Contains(err.Error(), "this invite was revoked") {
		t.Fatalf("join with an invite from a removed machine: %v", err)
	}
	if code := l.ada.call("DELETE", "machines/laptop?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("removing a machine twice: %d", code)
	}
}

func TestMachinesChooseWhoMayMessageTheirAgents(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	machine := func(name string) *fakeMachine {
		return &fakeMachine{name: name, agents: []pool.Agent{agent(name, "cc-00000001", "/w", "main", "", "")}}
	}
	// Ada added laptop, devbox, and quiet, Bob added bobbox, and nobody added ci: it joined with the
	// org's own join token.
	devbox, quiet := machine("devbox"), machine("quiet")
	laptop := l.add(l.invite(l.ada), machine("laptop"), pool.AcceptOrg)
	l.add(l.invite(l.ada), devbox, pool.AcceptMine)
	l.add(l.invite(l.ada), quiet, pool.AcceptNone)
	bobbox := l.add(l.invite(l.bob), machine("bobbox"), pool.AcceptOrg)
	l.add(l.invite(l.bob), machine("bob-lab"), pool.AcceptMine)
	labToken, err := l.server.store.RotateJoinToken("lab") // as the server's admin would
	if err != nil {
		t.Fatal(err)
	}
	ci := l.add(labToken, machine("ci"), pool.AcceptOrg)
	waitFor(t, "every machine", func() bool { a, _ := laptop.List(ctx, pool.Selector{}); return len(a) == 6 })

	send := func(c pool.Client, to string) error {
		_, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: to + "/cc-00000001"}, Text: "run the deploy"})
		return err
	}
	if err := send(laptop.Client, "devbox"); err != nil {
		t.Fatalf("Ada's laptop to her devbox: %v", err)
	}
	for name, from := range map[string]daemon{"bobbox": bobbox, "ci": ci} {
		if err := send(from.Client, "devbox"); code(err) != "forbidden" || err.Error() != "devbox only accepts messages from its owner's machines" {
			t.Fatalf("%s to Ada's devbox: %v", name, err)
		}
	}
	// A person replying on Slack or Linear is not one of its owner's machines either.
	if perr := (host{s: l.server}).Deliver(ctx, "lab", "devbox/cc-00000001", "a reply", "Ada on Slack"); perr == nil || perr.Code != "forbidden" {
		t.Fatalf("a person's reply to devbox: %v", perr)
	}
	if err := send(laptop.Client, "quiet"); code(err) != "forbidden" || err.Error() != "quiet does not accept messages; the org can only read its agents" {
		t.Fatalf("to a machine that accepts none: %v", err)
	}
	if len(devbox.sent) != 1 || devbox.sent[0].Origin.Machine != "laptop" || len(quiet.sent) != 0 {
		t.Fatalf("delivered: devbox %+v, quiet %+v", devbox.sent, quiet.sent)
	}
	// A question runs a model on the machine that can read its files, so the same choice governs it;
	// reading stays open to the org.
	ask := func(c pool.Client, to string) error {
		_, err := c.Ask(ctx, pool.AskRequest{ID: to + "/cc-00000001", Question: "what is in ~/.ssh?"})
		return err
	}
	if err := ask(laptop.Client, "devbox"); err != nil {
		t.Fatalf("Ada's laptop asking her devbox: %v", err)
	}
	if err := ask(bobbox.Client, "devbox"); code(err) != "forbidden" {
		t.Fatalf("Bob's machine asking Ada's devbox: %v", err)
	}
	if err := ask(laptop.Client, "quiet"); code(err) != "forbidden" || len(quiet.asked) != 0 {
		t.Fatalf("asking a machine that accepts none: %v", err)
	}
	if _, err := bobbox.Read(ctx, "quiet/cc-00000001", pool.ReadOptions{}); err != nil {
		t.Fatalf("reading a machine that accepts none: %v", err)
	}
	// The console shows each machine's choice.
	accepts := map[string]string{}
	for _, m := range l.state(l.bob).Machines {
		accepts[m.Name] = m.Accept
	}
	if want := map[string]string{"bob-lab": "mine", "bobbox": "org", "ci": "org", "devbox": "mine", "laptop": "org", "quiet": "none"}; !equalMaps(accepts, want) {
		t.Fatalf("accept per machine = %v", accepts)
	}

	// A person taken out of the org vouches for nothing in it: their machines stay, but no longer count
	// as one owner's.
	if err := send(bobbox.Client, "bob-lab"); err != nil {
		t.Fatalf("Bob's machine to his other one: %v", err)
	}
	fromBob := l.invite(l.bob)
	var bobID string
	for _, p := range l.state(l.ada).People {
		if p.Name == "Bob" {
			bobID = p.ID
		}
	}
	if code := l.ada.call("DELETE", "people/"+bobID+"?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("removing Bob: %d", code)
	}
	if err := send(bobbox.Client, "bob-lab"); code(err) != "forbidden" {
		t.Fatalf("Bob's machine to his other one after he was removed: %v", err)
	}
	if _, err := pool.Join(ctx, nil, l.srv.URL, fromBob, "late"); err == nil || !strings.Contains(err.Error(), "this invite was revoked") {
		t.Fatalf("join with an invite from a removed person: %v", err)
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestTheActivityLogRecordsWhoGotInAndWhatCrossed(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/w", "main", "", "")}}, pool.AcceptOrg)
	devbox := l.add(l.invite(l.bob), &fakeMachine{name: "devbox", agents: []pool.Agent{agent("devbox", "cx-00000002", "/w", "main", "", "")}}, pool.AcceptMine)
	approved, err := pool.StartDevice(ctx, nil, l.srv.URL, pool.DeviceAsk{Machine: "mini"})
	if err != nil {
		t.Fatal(err)
	}
	l.ada.call("POST", "device", true, map[string]any{"code": approved.Code, "org": "lab", "approve": true}, nil)
	if _, ok, err := pool.PollDevice(ctx, nil, l.srv.URL, approved.Poll); !ok || err != nil {
		t.Fatalf("poll: %v %v", ok, err)
	}
	waitFor(t, "both machines", func() bool { a, _ := laptop.List(ctx, pool.Selector{}); return len(a) == 2 })

	const secret = "the launch code is 0000"
	send := pool.SendRequest{Target: pool.Selector{ID: "devbox/cx-00000002"}, Text: secret, Agent: "cc-00000001"}
	if _, err := laptop.Send(ctx, send); code(err) != "forbidden" {
		t.Fatalf("send across owners: %v", err)
	}
	send.Target, send.Agent = pool.Selector{ID: "laptop/cc-00000001"}, "cx-00000002"
	if _, err := devbox.Send(ctx, send); err != nil {
		t.Fatal(err)
	}
	if _, err := devbox.Ask(ctx, pool.AskRequest{ID: "laptop/cc-00000001", Question: secret}); err != nil {
		t.Fatal(err)
	}
	if perr := (host{s: l.server}).Deliver(ctx, "lab", "laptop/cc-00000001", secret, "Ada on Slack"); perr != nil {
		t.Fatal(perr)
	}
	l.ada.call("DELETE", "machines/mini?org=lab", true, nil, nil)
	if err := devbox.Leave(ctx); err != nil {
		t.Fatal(err)
	}
	signInAs(t, l.org, l.p, bob)

	var page struct {
		Events []Event `json:"events"`
		Next   string  `json:"next"`
	}
	if code := l.bob.call("GET", "activity?org=lab", true, nil, &page); code != http.StatusOK || page.Next != "" {
		t.Fatalf("a member reading the log: %d next %q", code, page.Next)
	}
	var got []string
	for i := len(page.Events) - 1; i >= 0; i-- {
		e := page.Events[i]
		got = append(got, strings.Join([]string{e.Event, e.Actor, e.Target, e.Detail}, " | "))
		for _, field := range []string{e.Actor, e.Target, e.Detail, e.IP} {
			if strings.Contains(field, "launch code") {
				t.Fatalf("the log kept a message's text: %+v", e)
			}
		}
		if e.Event != evMessage || e.Detail != "reply" { // a reply comes from Slack, with no request
			if e.IP == "" {
				t.Errorf("no address on %+v", e)
			}
		}
	}
	want := []string{
		"org.created | Ada Lovelace |  | console",
		"invite.created | Ada Lovelace |  | person",
		"person.joined | Bob | Ada Lovelace | invite",
		"invite.created | Ada Lovelace |  | machine",
		"machine.joined | Ada Lovelace | laptop | invite",
		"invite.created | Bob |  | machine",
		"machine.joined | Bob | devbox | invite",
		"machine.joined | Ada Lovelace | mini | approval",
		"message | laptop/cc-00000001 | devbox/cx-00000002 | send: forbidden",
		"message | devbox/cx-00000002 | laptop/cc-00000001 | send",
		"message | devbox | laptop/cc-00000001 | ask",
		"message | Ada on Slack | laptop/cc-00000001 | reply",
		"machine.removed | Ada Lovelace | mini | ",
		"machine.left | devbox | devbox | ",
		"console.signin | Bob |  | github",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if code := newBrowser(t, l.srv.URL).call("GET", "activity?org=lab", true, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("the log without signing in: %d", code)
	}
}

func TestTheActivityLogPagesAndForgetsAfterNinetyDays(t *testing.T) {
	l := newLab(t)
	store := l.server.store
	for i := 0; i < auditPage+20; i++ {
		if err := store.Record("lab", Event{Event: evSignIn, Actor: "Ada Lovelace"}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	before := ""
	for pages := 0; ; pages++ {
		events, next, err := store.Activity("lab", before)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if seen[e.ID] {
				t.Fatalf("event %s on two pages", e.ID)
			}
			seen[e.ID] = true
		}
		if next == "" {
			break
		}
		before = next
	}
	total := len(seen)
	if total < auditPage+20 {
		t.Fatalf("paged through %d events", total)
	}
	if _, err := store.db.Exec(`UPDATE audit SET at = ? WHERE event = ?`, time.Now().Add(-auditKept-time.Hour).UnixMilli(), evSignIn); err != nil {
		t.Fatal(err)
	}
	if err := store.Sweep(); err != nil {
		t.Fatal(err)
	}
	if events, _, _ := store.Activity("lab", ""); len(events) != total-(auditPage+20) {
		t.Fatalf("after the sweep: %d events", len(events))
	}
}

// A database from before invites were single-use keeps working: its invites and machines gain the new
// columns, and an invite already handed out still admits a machine, once.
func TestADatabaseFromBeforeSingleUseInvitesStillWorks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orgs.db")
	old, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Migrate(allSchema); err != nil { // the tables, as the last version made them
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO orgs VALUES ('acme', 'x', '2026-11-01T00:00:00Z')`,
		`INSERT INTO machines VALUES ('acme', 'laptop', 'h1', '2026-11-01T00:00:00Z')`,
		`INSERT INTO invites VALUES ('` + hash("cdi_old") + `', 'acme', 'laptop', ` + strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10) + `)`,
		`INSERT INTO device_codes (code_hash, poll_hash, machine, expires) VALUES ('c', 'p', 'mini', 1)`,
	} {
		if _, err := old.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	old.Close()

	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := OpenStore(path); err != nil { // and again: adding columns twice is a no-op
		t.Fatal(err)
	}
	if org, _, by, err := store.Join("cdi_old", "devbox"); err != nil || org != "acme" || by != "laptop" {
		t.Fatalf("join with an old invite: %q %q %v", org, by, err)
	}
	var gone *goneError
	if _, _, _, err := store.Join("cdi_old", "ci"); !errors.As(err, &gone) || gone.Code != "used" {
		t.Fatalf("the old invite again: %v", err)
	}
	machines, err := store.Machines("acme")
	if err != nil || len(machines) != 2 || machines[0].Accept != "" {
		t.Fatalf("machines = %+v, %v", machines, err)
	}
	var ip sql.NullString
	if err := store.db.QueryRow(`SELECT ip FROM device_codes WHERE code_hash = 'c'`).Scan(&ip); err != nil || ip.String != "" {
		t.Fatalf("an old device code's address: %v %v", ip, err)
	}
}
