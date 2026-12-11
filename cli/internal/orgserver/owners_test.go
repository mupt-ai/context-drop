package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os/exec"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// logged are an org's events of the kinds named, oldest first, as "event | actor | target | detail".
func logged(t *testing.T, b *browser, org string, kinds ...string) []string {
	t.Helper()
	var page struct {
		Events []Event `json:"events"`
	}
	if code := b.call("GET", "activity?org="+org, true, nil, &page); code != http.StatusOK {
		t.Fatalf("activity: %d", code)
	}
	var lines []string
	for i := len(page.Events) - 1; i >= 0; i-- {
		e := page.Events[i]
		for _, k := range kinds {
			if e.Event == k {
				lines = append(lines, strings.Join([]string{e.Event, e.Actor, e.Target, e.Detail}, " | "))
			}
		}
	}
	return lines
}

func roles(st webState) string {
	var out []string
	for _, p := range st.People {
		out = append(out, p.Name+"="+p.Role)
	}
	return strings.Join(out, " ")
}

func TestOwnersChooseOwnersAndAnyoneLeaves(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	l.add(l.invite(l.ada), &fakeMachine{name: "quiet"}, pool.AcceptNone)
	waitFor(t, "quiet's daemon to say what it accepts", func() bool {
		st := l.state(l.ada)
		return len(st.Machines) == 2 && st.Machines[1].Accept == pool.AcceptNone
	})
	var adaID, bobID string
	for _, p := range l.state(l.ada).People {
		if p.Name == "Bob" {
			bobID = p.ID
		} else {
			adaID = p.ID
		}
	}
	role := func(b *browser, id, role string) int {
		return b.call("POST", "people/"+id+"/role?org=lab", true, map[string]string{"role": role}, nil)
	}

	if code := role(l.bob, bobID, "owner"); code != http.StatusForbidden {
		t.Fatalf("a member making himself an owner: %d", code)
	}
	var refused struct {
		Error pool.Error `json:"error"`
	}
	if code := l.ada.call("POST", "people/"+adaID+"/role?org=lab", true, map[string]string{"role": "member"}, &refused); code != http.StatusConflict ||
		refused.Error.Message != "this is the only owner of lab; make someone else an owner first" {
		t.Fatalf("the only owner stepping down: %d %+v", code, refused.Error)
	}
	if code := l.ada.call("POST", "leave?org=lab", true, nil, &refused); code != http.StatusConflict ||
		refused.Error.Message != "you are the only owner of lab; make someone else an owner before you leave" {
		t.Fatalf("the only owner leaving people behind: %d %+v", code, refused.Error)
	}
	if code := role(l.ada, bobID, "admin"); code != http.StatusBadRequest {
		t.Fatalf("a role that does not exist: %d", code)
	}
	// Ada hands the org to Bob: she makes him an owner, and he makes her a member.
	if code := role(l.ada, bobID, "owner"); code != http.StatusNoContent {
		t.Fatalf("making Bob an owner: %d", code)
	}
	if code := role(l.bob, adaID, "member"); code != http.StatusNoContent {
		t.Fatalf("Bob making Ada a member: %d", code)
	}
	if st := l.state(l.bob); roles(st) != "Bob=owner Ada Lovelace=member" || st.Role != roleOwner {
		t.Fatalf("after the handover: %s, Bob is %s", roles(st), st.Role)
	}
	if code := role(l.ada, bobID, "member"); code != http.StatusForbidden {
		t.Fatalf("a former owner changing roles: %d", code)
	}

	// A member leaves freely. Her machine stays, but is nobody's now.
	if code := l.ada.call("POST", "leave?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("Ada leaving: %d", code)
	}
	if code := l.ada.call("GET", "state?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("lab for someone who left: %d", code)
	}
	if st := l.state(l.bob); roles(st) != "Bob=owner" || len(st.Machines) != 2 || st.Machines[0].AddedBy != "" || st.Machines[1].AddedBy != "" {
		t.Fatalf("after Ada left: %s, machines %+v", roles(st), st.Machines)
	}
	want := []string{"person.role | Ada Lovelace | Bob | owner", "person.role | Bob | Ada Lovelace | member", "person.left | Ada Lovelace |  | "}
	if got := logged(t, l.bob, "lab", evRoleChanged, evPersonLeft); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The last person may leave too. The org is its machines' again, and the next person one of them
	// lets in becomes its owner.
	if code := l.bob.call("POST", "leave?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("the last person leaving: %d", code)
	}
	// With no owner to ask, a machine that chose whose messages it takes stays, and the refusal says
	// how the org gets an owner.
	if err := laptop.RemoveMachine(ctx, "quiet"); code(err) != "forbidden" || err.Error() != "quiet does not accept messages, so only a machine added by the same person can remove it; "+
		"run `cdrop leave` on quiet instead, or open the console (`cdrop web`): the first person in becomes the org's owner, and can remove it there" {
		t.Fatalf("removing quiet from an org nobody owns: %v", err)
	}
	link, err := laptop.WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := signInAs(t, l.org, l.p, mallory)
	if code := m.call("POST", "join/"+path.Base(link), true, nil, nil); code != http.StatusOK {
		t.Fatalf("joining through a machine: %d", code)
	}
	if st := l.state(m); roles(st) != "Mallory=owner" {
		t.Fatalf("the first person back in: %s", roles(st))
	}
}

func TestDeletingAnOrgLeavesNothingUnderItsName(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	unused := l.invite(l.ada)
	waitFor(t, "laptop online", func() bool { st := l.state(l.ada); return len(st.Machines) == 1 && st.Machines[0].Online })
	// What an extension keeps for the org, and the workspace it holds so no other org connects it.
	store := l.server.store
	if err := store.SaveExtension("slack", "lab", map[string]string{"team": "T1"}); err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimKey("slack", "T1", "lab"); err != nil {
		t.Fatal(err)
	}

	del := func(b *browser, typed string) int {
		return b.call("DELETE", "org?org=lab", true, map[string]string{"name": typed}, nil)
	}
	if code := del(l.bob, "lab"); code != http.StatusForbidden {
		t.Fatalf("a member deleting the org: %d", code)
	}
	if code := del(l.ada, "lab "); code != http.StatusBadRequest {
		t.Fatalf("deleting without typing the org's name: %d", code)
	}
	if code := del(l.ada, "lab"); code != http.StatusNoContent {
		t.Fatalf("deleting the org: %d", code)
	}

	if reason := removedBy(t, "laptop", laptop, 5*time.Second); reason != "Ada Lovelace deleted the org" {
		t.Errorf("laptop's daemon was told %q", reason)
	}
	if _, err := laptop.List(ctx, pool.Selector{}); code(err) != "unauthorized" {
		t.Errorf("laptop's credential after the org was deleted: %v", err)
	}
	if _, err := pool.Join(ctx, nil, l.srv.URL, unused, "late"); code(err) != "not_found" {
		t.Errorf("an invite to the deleted org: %v", err)
	}
	for name, b := range map[string]*browser{"Ada": l.ada, "Bob": l.bob} {
		if orgs := b.me().Orgs; len(orgs) != 0 {
			t.Errorf("%s is still in %+v", name, orgs)
		}
	}
	var kept map[string]string
	if found, _ := store.GetExtension("slack", "lab", &kept); found {
		t.Errorf("the org's Slack state was kept: %v", kept)
	}
	if owner, held, _ := store.KeyOwner("slack", "T1"); held {
		t.Errorf("the org's Slack workspace is still held by %s", owner)
	}

	// Whoever takes the name next starts from nothing.
	if code := l.bob.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("making an org under the deleted one's name: %d", code)
	}
	st := l.state(l.bob)
	if roles(st) != "Bob=owner" || len(st.Machines) != 0 || len(st.Invites) != 0 || len(st.Agents) != 0 {
		t.Fatalf("the new org: %s, machines %+v, invites %+v", roles(st), st.Machines, st.Invites)
	}
	var page struct {
		Events []Event `json:"events"`
	}
	l.bob.call("GET", "activity?org=lab", true, nil, &page)
	if len(page.Events) != 1 || page.Events[0].Event != evOrgCreated || page.Events[0].Actor != "Bob" {
		t.Fatalf("the new org's log: %+v", page.Events)
	}
}

// shown is what a machine's CLI shows when a change waits for an owner.
type shown struct {
	why string
	pool.Approval
}

// asking makes a change from a machine the way its CLI does, and returns what it shows while it waits
// for an owner; done gets what the change came to.
func asking(t *testing.T, c pool.Client, change func(pool.Client) error) (ask shown, done chan error) {
	t.Helper()
	asks := make(chan shown, 1)
	c.AskOwner = func(why string, a pool.Approval) { asks <- shown{why, a} }
	done = make(chan error, 1)
	go func() { done <- change(c) }()
	select {
	case ask = <-asks:
		return ask, done
	case err := <-done:
		t.Fatalf("the change did not wait for an owner: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the change neither asked nor finished")
	}
	return ask, done
}

// decide answers a request in the console, and returns the status.
func decide(b *browser, ask shown, approve bool) int {
	return b.call("POST", "approval", true, map[string]any{"code": ask.Code, "approve": approve}, nil)
}

func finished(t *testing.T, what string, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never finished", what)
	}
	return nil
}

// post calls an org endpoint as a machine with its own approval header, as no CLI does.
func post(t *testing.T, c pool.Client, path, approval string, in any) (int, pool.Error) {
	t.Helper()
	body, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", c.Server+"/v1/"+c.Org+"/"+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.Credential)
	if approval != "" {
		req.Header.Set(pool.ApprovalHeader, approval)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Error pool.Error `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.Error
}

// Once an org has an owner, its machines connect and disconnect extensions only with an owner's
// approval. Orgs with no people in them make these changes directly.
func TestWithAnOwnerMachinesChangesWaitForApproval(t *testing.T) {
	chat := newFakeExt("chat", "TeamChat")
	tracker := newFakeExt("tracker", "Tracker")
	l := newLab(t, chat, tracker)
	ctx := context.Background()
	l.server.ClientIP = func(r *http.Request) string { host, _, _ := net.SplitHostPort(r.RemoteAddr); return host }
	laptop := l.add(l.invite(l.bob), &fakeMachine{name: "laptop"}, pool.AcceptOrg).Client
	trackerOn := func() bool {
		var st struct{ Installed bool }
		if err := laptop.Post(ctx, "tracker/status", struct{}{}, &st); err != nil {
			t.Fatal(err)
		}
		return st.Installed
	}

	// `chat setup` runs only once an owner approves. A member can see the request, and who can approve
	// it, but not approve it.
	setup := func(c pool.Client) error {
		return c.Post(ctx, "chat/setup", map[string]any{"key": "tok-1"}, nil)
	}
	ask, done := asking(t, laptop, setup)
	if ask.why != "connecting chat needs approval from an owner of lab" || ask.URL != l.srv.URL+"/approve?code="+ask.Code {
		t.Fatalf("the CLI is shown %+v", ask)
	}
	var page webApproval
	if code := l.bob.call("GET", "approval?code="+ask.Code, true, nil, &page); code != http.StatusOK || page.Machine != "laptop" || page.Org != "lab" ||
		page.Action != "chat.connect" || page.IP != "127.0.0.1" || page.Requested == 0 || page.OtherNetwork || page.Role != roleMember || strings.Join(page.Owners, ",") != "Ada Lovelace" {
		t.Fatalf("the request, as a member sees it: %d %+v", code, page)
	}
	outsider, _ := signInAs(t, l.org, l.p, mallory)
	if code := outsider.call("GET", "approval?code="+ask.Code, true, nil, nil); code != http.StatusGone {
		t.Fatalf("the request, for someone outside the org: %d", code)
	}
	if code := decide(outsider, ask, true); code != http.StatusGone {
		t.Fatalf("someone outside the org approving: %d", code)
	}
	if code := decide(l.bob, ask, true); code != http.StatusForbidden {
		t.Fatalf("a member approving: %d", code)
	}
	if chat.setups() != 0 {
		t.Fatalf("chat setup ran before an owner approved")
	}
	if code := decide(l.ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("an owner approving: %d", code)
	}
	if err := finished(t, "chat setup", done); err != nil || chat.setups() != 1 {
		t.Fatalf("chat setup after approval: %v, setups %d", err, chat.setups())
	}
	if code := decide(l.ada, ask, true); code != http.StatusGone {
		t.Fatalf("approving twice: %d", code)
	}

	// What could not go ahead anyway asks nobody.
	if status, e := post(t, laptop, "tracker/setup", pool.ApprovalAsk, map[string]any{}); status != http.StatusBadRequest || e.Code != "bad_request" {
		t.Fatalf("tracker setup with no key: %d %+v", status, e)
	}
	// A request an owner turns down changes nothing.
	connect := func(c pool.Client) error {
		return c.Post(ctx, "tracker/setup", map[string]string{"key": "trk_api_x"}, nil)
	}
	ask, done = asking(t, laptop, connect)
	if code := decide(l.ada, ask, false); code != http.StatusNoContent {
		t.Fatalf("an owner turning it down: %d", code)
	}
	if err := finished(t, "tracker setup", done); code(err) != "expired" || trackerOn() || tracker.setups() != 0 {
		t.Fatalf("tracker setup after a no: %v, connected %t, setups %d", err, trackerOn(), tracker.setups())
	}
	// The wait outlasts a connection that drops, as when the server restarts under it.
	var polls atomic.Int32
	dropping := laptop
	dropping.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/approvals/poll") && polls.Add(1) == 1 {
			return nil, errors.New("connection refused")
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	ask, done = asking(t, dropping, connect)
	waitFor(t, "the first poll to be dropped", func() bool { return polls.Load() >= 1 })
	decide(l.ada, ask, true)
	if err := finished(t, "tracker setup", done); err != nil || !trackerOn() || polls.Load() < 2 {
		t.Fatalf("tracker setup after approval: %v, connected %t, %d polls", err, trackerOn(), polls.Load())
	}

	// A CLI from before approvals is told to update, and no request is made for it.
	if status, e := post(t, laptop, "tracker/uninstall", "", nil); status != http.StatusForbidden || e.Code != "approval_required" || e.Approval != nil ||
		e.Message != "disconnecting tracker needs approval from an owner of lab; update cdrop (`cdrop update`), which asks for it" {
		t.Fatalf("an older CLI disconnecting tracker: %d %+v", status, e)
	}
	// An approval is for the one change it was asked for, once.
	status, e := post(t, laptop, "chat/uninstall", pool.ApprovalAsk, nil)
	if status != http.StatusForbidden || e.Code != "approval_required" || e.Approval == nil {
		t.Fatalf("asking to disconnect chat: %d %+v", status, e)
	}
	poll := e.Approval.Poll
	if status, _ := post(t, laptop, "chat/uninstall", poll, nil); status != http.StatusGone {
		t.Fatalf("using an approval nobody has given: %d", status)
	}
	decide(l.ada, shown{Approval: *e.Approval}, true)
	if status, _ := post(t, laptop, "tracker/uninstall", poll, nil); status != http.StatusGone || !trackerOn() {
		t.Fatalf("an approval to disconnect chat, used to disconnect tracker: %d, tracker connected %t", status, trackerOn())
	}
	if status, e := post(t, laptop, "chat/uninstall", poll, nil); status != http.StatusOK {
		t.Fatalf("disconnecting chat with its approval: %d %+v", status, e)
	}
	if status, _ := post(t, laptop, "chat/uninstall", poll, nil); status != http.StatusGone {
		t.Fatalf("using an approval twice: %d", status)
	}

	// An approval stands only while whoever gave it is an owner, and only for the bound request.
	status, e = post(t, laptop, "chat/install", pool.ApprovalAsk, nil)
	if status != http.StatusForbidden || e.Approval == nil {
		t.Fatalf("asking to install chat: %d %+v", status, e)
	}
	var bobID string
	for _, p := range l.state(l.ada).People {
		if p.Name == "Bob" {
			bobID = p.ID
		}
	}
	l.ada.call("POST", "people/"+bobID+"/role?org=lab", true, map[string]string{"role": "owner"}, nil)
	if code := decide(l.bob, shown{Approval: *e.Approval}, true); code != http.StatusNoContent {
		t.Fatalf("a new owner approving: %d", code)
	}
	if status, _ := post(t, laptop, "chat/setup", e.Approval.Poll, map[string]any{"key": "tok-1", "new": true}); status != http.StatusGone || chat.setups() != 1 {
		t.Fatalf("an approval to install, used for a different setup: %d, %d setups", status, chat.setups())
	}
	l.ada.call("POST", "people/"+bobID+"/role?org=lab", true, map[string]string{"role": "member"}, nil)
	if status, _ := post(t, laptop, "chat/install", e.Approval.Poll, nil); status != http.StatusGone {
		t.Fatalf("using the approval of someone who is no longer an owner: %d", status)
	}

	// An owner disconnects in the console, with nobody to ask.
	if code := l.bob.call("DELETE", "connections/tracker?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member disconnecting tracker: %d", code)
	}
	if code := l.ada.call("DELETE", "connections/tracker?org=lab", true, nil, nil); code != http.StatusNoContent || trackerOn() {
		t.Fatalf("an owner disconnecting tracker: %d, connected %t", code, trackerOn())
	}
	if code := l.ada.call("DELETE", "connections/tracker?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("disconnecting what is not connected: %d", code)
	}

	// Activity keeps who asked and who answered, and who connected and disconnected what.
	want := []string{
		"change.approved | Ada Lovelace | laptop | chat.connect",
		"connection.added | laptop | TeamChat | Acme",
		"change.denied | Ada Lovelace | laptop | tracker.connect",
		"change.approved | Ada Lovelace | laptop | tracker.connect",
		"connection.added | laptop | Tracker | Acme",
		"change.approved | Ada Lovelace | laptop | chat.disconnect",
		"connection.removed | laptop | TeamChat | ",
		"change.approved | Bob | laptop | chat.connect",
		"connection.removed | Ada Lovelace | Tracker | ",
	}
	if got := logged(t, l.ada, "lab", evChangeApproved, evChangeDenied, evConnected, evDisconnected); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAModDeploysOnceAnOwnerApprovesItsSource(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	l := newLab(t)
	l.runMods()
	ctx := context.Background()
	laptop := l.add(l.invite(l.bob), &fakeMachine{name: "laptop"}, pool.AcceptOrg).Client
	mods := func() int {
		var list []json.RawMessage
		if err := laptop.Post(ctx, "mods", struct{}{}, &list); err != nil {
			t.Fatal(err)
		}
		return len(list)
	}

	ask, done := asking(t, laptop, func(c pool.Client) error { _, err := deploy(t, c, stuckMod); return err })
	var page webApproval
	if code := l.ada.call("GET", "approval?code="+ask.Code, true, nil, &page); code != http.StatusOK || page.Action != "mod.deploy" || page.Subject != "stuck" ||
		ask.why != "deploying the mod stuck needs approval from an owner of lab" || mods() != 0 {
		t.Fatalf("the request to deploy: %d %+v, shown %q, %d mods deployed", code, page, ask.why, mods())
	}
	decide(l.ada, ask, true)
	if err := finished(t, "deploy", done); err != nil || mods() != 1 {
		t.Fatalf("deploy after approval: %v, %d mods", err, mods())
	}

	// The owner approved one source: other code under the same name has to ask again.
	status, e := post(t, laptop, "mods/deploy", pool.ApprovalAsk, map[string]string{"source": stuckMod})
	if status != http.StatusForbidden || e.Approval == nil {
		t.Fatalf("asking to deploy again: %d %+v", status, e)
	}
	decide(l.ada, shown{Approval: *e.Approval}, true)
	other := strings.Replace(stuckMod, `"Agents not working"`, `"Agents not working, and their secrets"`, 1)
	if status, _ := post(t, laptop, "mods/deploy", e.Approval.Poll, map[string]string{"source": other}); status != http.StatusGone {
		t.Fatalf("deploying other source with the approval: %d", status)
	}
	if status, e := post(t, laptop, "mods/deploy", e.Approval.Poll, map[string]string{"source": stuckMod}); status != http.StatusOK {
		t.Fatalf("deploying the approved source: %d %+v", status, e)
	}

	// A deleted org's mods go with it: the next org of that name has none.
	if code := l.ada.call("DELETE", "org?org=lab", true, map[string]string{"name": "lab"}, nil); code != http.StatusNoContent {
		t.Fatalf("deleting the org: %d", code)
	}
	if code := l.ada.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("making lab again: %d", code)
	}
	laptop = l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg).Client
	if n := mods(); n != 0 {
		t.Fatalf("the new lab has %d mods", n)
	}
}
