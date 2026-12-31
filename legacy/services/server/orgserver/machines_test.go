package orgserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/logintest"
)

// removedBy waits for a machine's daemon to stop, and returns who the server said removed it.
func removedBy(t *testing.T, name string, d daemon, wait time.Duration) string {
	t.Helper()
	select {
	case err := <-d.done:
		var removed *agentapi.RemovedError
		if !errors.As(err, &removed) {
			t.Fatalf("%s's daemon stopped with %v", name, err)
		}
		return removed.Reason
	case <-time.After(wait):
		t.Fatalf("%s's daemon kept running after its machine was removed", name)
	}
	return ""
}

// removals are the removals in lab's activity log, oldest first, and the address each came from.
func removals(t *testing.T, b *browser, query string) (lines, ips []string) {
	t.Helper()
	var page struct {
		Events []Event `json:"events"`
	}
	if code := b.call("GET", "activity"+query, true, nil, &page); code != http.StatusOK {
		t.Fatalf("activity: %d", code)
	}
	for i := len(page.Events) - 1; i >= 0; i-- {
		if e := page.Events[i]; e.Event == evMachineRemoved {
			lines = append(lines, strings.Join([]string{e.Actor, e.Target, e.Detail}, " | "))
			ips = append(ips, e.IP)
		}
	}
	return lines, ips
}

func TestMachinesListTheOrgAndRemoveEachOther(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	machine := func(name string) *fakeMachine {
		return &fakeMachine{name: name, agents: []agentapi.Agent{agent(name, "cc-00000001", "/w", "main", "", "")}}
	}
	// Ada added laptop, devbox, and quiet, and laptop invited mini, which makes mini Ada's too. Bob added
	// bobbox. Nobody added ci: it joined with the org's own join token.
	laptop := l.add(l.invite(l.ada), machine("laptop"), agentapi.AcceptOrg)
	devbox := l.add(l.invite(l.ada), machine("devbox"), agentapi.AcceptMine)
	quiet := l.add(l.invite(l.ada), machine("quiet"), agentapi.AcceptNone)
	bobbox := l.add(l.invite(l.bob), machine("bobbox"), agentapi.AcceptOrg)
	fromLaptop, err := laptop.Invite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	joined, err := agentapi.Join(ctx, nil, l.srv.URL, fromLaptop.Token, "mini") // its daemon never ran
	if err != nil {
		t.Fatal(err)
	}
	mini := agentapi.Client{Membership: joined}
	labToken, err := l.server.store.RotateJoinToken("lab") // as the server's admin would
	if err != nil {
		t.Fatal(err)
	}
	ci := l.add(labToken, machine("ci"), agentapi.AcceptOrg)
	waitFor(t, "every daemon", func() bool { a, _ := laptop.List(ctx, agentapi.Selector{}); return len(a) == 5 })

	list, err := bobbox.Machines(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range list {
		if _, err := time.Parse(time.RFC3339Nano, m.JoinedAt); err != nil || m.Online != (m.LastSeen > 0) {
			t.Errorf("%s joined at %q, online %t, last seen %d", m.Name, m.JoinedAt, m.Online, m.LastSeen)
		}
		got[m.Name] = fmt.Sprintf("online=%t agents=%d accept=%s by=%s via=%s removable=%t", m.Online, m.Agents, m.Accept, m.AddedBy, m.AddedByMachine, m.Removable)
	}
	want := map[string]string{
		"bobbox": "online=true agents=1 accept=org by=Bob via= removable=false", // the machine asking
		"ci":     "online=true agents=1 accept=org by= via= removable=true",
		"devbox": "online=true agents=1 accept=mine by=Ada Lovelace via= removable=false",
		"laptop": "online=true agents=1 accept=org by=Ada Lovelace via= removable=true",
		"mini":   "online=false agents=0 accept= by=Ada Lovelace via=laptop removable=true",
		"quiet":  "online=true agents=1 accept=none by=Ada Lovelace via= removable=false",
	}
	if !equalMaps(got, want) {
		t.Fatalf("bobbox's list of machines:\n%v\nwant:\n%v", got, want)
	}

	// A machine that chose whose messages it takes is removed by its owner's machines. Any other needs
	// an owner of the org to approve it.
	for name, from := range map[string]daemon{"devbox": bobbox, "quiet": ci} {
		if err := from.RemoveMachine(ctx, name); code(err) != "approval_required" {
			t.Fatalf("another owner's machine removing %s, with nobody asked: %v", name, err)
		}
	}
	if err := bobbox.RemoveMachine(ctx, "bobbox"); code(err) != "bad_request" || !strings.Contains(err.Error(), "run `cdrop leave` on it") {
		t.Fatalf("a machine removing itself: %v", err)
	}
	if err := bobbox.RemoveMachine(ctx, "nope"); code(err) != "not_found" {
		t.Fatalf("removing a machine the org does not have: %v", err)
	}
	if left, _ := bobbox.Machines(ctx); len(left) != 6 {
		t.Fatalf("refused removals removed something: %+v", left)
	}

	ask, done := asking(t, bobbox.Client, func(c agentapi.Client) error { return c.RemoveMachine(ctx, "devbox") })
	if ask.why != "removing devbox, which chose whose messages it takes, needs approval from an owner of lab" {
		t.Fatalf("Bob's machine asking to remove Ada's devbox shows %q", ask.why)
	}
	if code := decide(l.bob, ask, true); code != http.StatusForbidden {
		t.Fatalf("a member approving his own machine's request: %d", code)
	}
	if code := decide(l.ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("an owner approving it: %d", code)
	}
	if err := finished(t, "removing devbox", done); err != nil {
		t.Fatalf("removing devbox once approved: %v", err)
	}
	if err := mini.RemoveMachine(ctx, "quiet"); err != nil {
		t.Fatalf("a machine Ada's laptop invited removing her quiet: %v", err)
	}
	// One that takes the whole org's messages is removed by any machine.
	if err := ci.RemoveMachine(ctx, "laptop"); err != nil {
		t.Fatalf("ci removing laptop: %v", err)
	}
	for name, by := range map[string]string{"devbox": "bobbox", "quiet": "mini", "laptop": "ci"} {
		d := map[string]daemon{"devbox": devbox, "quiet": quiet, "laptop": laptop}[name]
		if reason := removedBy(t, name, d, 5*time.Second); reason != by+" removed it" {
			t.Errorf("%s's daemon was told %q", name, reason)
		}
		if _, err := d.List(ctx, agentapi.Selector{}); code(err) != "unauthorized" {
			t.Errorf("%s's credential after removal: %v", name, err)
		}
	}
	// Activity names the machine that removed each, the person who added that machine, and the owner
	// who let a removal through.
	if got := logged(t, l.ada, "lab", evChangeApproved); len(got) != 1 || got[0] != "change.approved | Ada Lovelace | bobbox | machine.remove devbox" {
		t.Fatalf("approvals in the log: %q", got)
	}
	lines, ips := removals(t, l.ada, "?org=lab")
	if want := []string{"bobbox | devbox | Bob", "mini | quiet | Ada Lovelace", "ci | laptop | "}; strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("removals in the log:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	for i, ip := range ips {
		if ip == "" {
			t.Errorf("no address on %q", lines[i])
		}
	}
}

// On a server without sign-in, the console is opened from a machine and speaks for it.
func TestAMachinesConsoleSessionRemovesWhatItsMachineMay(t *testing.T) {
	o := newOrg(t)
	ctx := context.Background()
	laptop := o.join(&fakeMachine{name: "laptop"})
	o.add(o.token, &fakeMachine{name: "devbox"}, agentapi.AcceptMine)
	o.add(o.token, &fakeMachine{name: "quiet"}, agentapi.AcceptNone)
	joined, err := agentapi.Join(ctx, nil, o.srv.URL, o.token, "old")
	if err != nil {
		t.Fatal(err)
	}
	link, err := laptop.WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t, o.srv.URL)
	if code := b.call("POST", "session", true, map[string]string{"token": strings.TrimPrefix(link, o.srv.URL+"/#login=")}, nil); code != http.StatusOK {
		t.Fatalf("sign-in: %d", code)
	}
	var st webState
	waitFor(t, "the daemons to say what they accept", func() bool {
		st = webState{} // decoding into the last answer would keep what this one leaves out
		b.call("GET", "state", true, nil, &st)
		return len(st.Machines) == 4 && st.Machines[0].Accept == agentapi.AcceptMine && st.Machines[3].Accept == agentapi.AcceptNone
	})
	for i, removable := range []bool{false, false, true, false} { // devbox, laptop, old, quiet
		if st.Machines[i].Removable != removable {
			t.Errorf("the console offers to remove %s: %t", st.Machines[i].Name, st.Machines[i].Removable)
		}
	}
	// The org has no owner to ask, so a machine that chose whose messages it takes stays.
	for name, why := range map[string]string{
		"devbox": "devbox only accepts messages from its owner's machines, so only they can remove it; run `cdrop leave` on devbox instead",
		"quiet":  "quiet does not accept messages, so only a machine added by the same person can remove it; run `cdrop leave` on quiet instead",
	} {
		if err := laptop.RemoveMachine(ctx, name); code(err) != "forbidden" || err.Error() != why {
			t.Errorf("laptop removing %s: %v", name, err)
		}
	}
	for name, want := range map[string]int{"devbox": http.StatusForbidden, "laptop": http.StatusBadRequest, "old": http.StatusNoContent} {
		if code := b.call("DELETE", "machines/"+name, true, nil, nil); code != want {
			t.Errorf("laptop's session removing %s: %d", name, code)
		}
	}
	if _, err := (agentapi.Client{Membership: joined}).List(ctx, agentapi.Selector{}); code(err) != "unauthorized" {
		t.Fatalf("old's credential after removal: %v", err)
	}
	if lines, _ := removals(t, b, ""); len(lines) != 1 || lines[0] != "laptop | old | " {
		t.Fatalf("removals in the log: %q", lines)
	}
}

// A close frame carries 123 bytes at most: a longer reason would not be sent at all.
func TestADaemonHearsWhoRemovedItHoweverLongTheirName(t *testing.T) {
	l := newLab(t)
	name := strings.TrimSpace(strings.Repeat("Жюль Верн ", 12))
	var link struct {
		URL string `json:"url"`
	}
	l.ada.call("POST", "people/invite?org=lab", true, nil, &link)
	jules, _ := signInAs(t, l.org, l.p, logintest.Person{ID: "1003", Email: "jules@example.com", Name: name, Verified: true})
	if code := jules.call("POST", "join/"+path.Base(link.URL), true, nil, nil); code != http.StatusOK {
		t.Fatalf("joining lab: %d", code)
	}
	nautilus := l.add(l.invite(jules), &fakeMachine{name: "nautilus"}, agentapi.AcceptOrg)
	waitFor(t, "nautilus online", func() bool { st := l.state(l.ada); return len(st.Machines) == 1 && st.Machines[0].Online })
	if code := jules.call("DELETE", "machines/nautilus?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("removing nautilus: %d", code)
	}
	reason := removedBy(t, "nautilus", nautilus, 5*time.Second)
	if !strings.HasPrefix(reason, "Жюль Верн Жюль Верн") || !strings.HasSuffix(reason, "…") || !utf8.ValidString(reason) {
		t.Fatalf("the daemon was told %q", reason)
	}
}

func TestAMachineIsToldWhereItMayStartAgents(t *testing.T) {
	machines := []agentapi.MachineInfo{
		{Name: "laptop", AddedByID: "u_ada"},
		{Name: "desk", AddedByID: "u_ada", AllowStart: []string{agentapi.StartMine}},
		{Name: "bob", AddedByID: "u_bob", AllowStart: []string{agentapi.StartMine, "u_ada"}},
		{Name: "ci", AllowStart: []string{"desk"}},
		{Name: "open", AllowStart: []string{agentapi.StartOrg}},
		{Name: "closed", AddedByID: "u_ada"}, // nobody may, or its daemon never said
	}
	by := map[string]agentapi.MachineInfo{}
	for _, m := range machines {
		by[m.Name] = m
	}
	for _, c := range []struct {
		from, on string
		want     bool
	}{
		{"laptop", "laptop", true}, // a machine starts its own agents
		{"laptop", "desk", true},   // the same person added both
		{"laptop", "bob", true},    // bob names ada
		{"desk", "ci", true}, {"laptop", "ci", false},
		{"ci", "open", true}, {"ci", "desk", false}, {"ci", "bob", false},
		{"laptop", "closed", false},
		{"", "open", false}, // a person in the console is no machine
	} {
		if got := startable(c.from, machines, by[c.on]); got != c.want {
			t.Errorf("startable(%q on %q) = %v, want %v", c.from, c.on, got, c.want)
		}
	}
	for header, want := range map[string]string{"org": "org", "mine,desk,u_ada": "mine,desk,u_ada", "nobody": "nobody", "": "", "mine,,x y": "", "nobody,org": ""} {
		if got := allowStartSaid(header); got != want {
			t.Errorf("allowStartSaid(%q) = %q, want %q", header, got, want)
		}
	}
}
