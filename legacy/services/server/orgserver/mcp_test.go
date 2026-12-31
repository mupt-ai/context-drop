package orgserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/hires"
	"contextdrop.dev/context-drop/legacy/services/server/mcpremote"
	"contextdrop.dev/context-drop/legacy/services/server/mcpremote/mcptest"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/orgtest"
)

// mcpLab is an org with an owner, a member, hires and a laptop, and an MCP server to add.
type mcpLab struct {
	orgtest.Lab
	hires  *hires.Ext
	laptop agentapi.Client
	at     *mcptest.Server
}

func newMCPLab(t *testing.T) mcpLab {
	t.Helper()
	ext := orgtest.NewAgents(t, "")
	l := orgtest.NewLab(t, ext)
	l.Server.MCP = mcpremote.NewClient(true)
	laptop := &orgtest.FakeMachine{Name: "laptop", AgentList: []agentapi.Agent{orgtest.Agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-12-20T10:00:00Z")}}
	c := l.Add(l.Invite(l.Ada), laptop, agentapi.AcceptOrg)
	orgtest.WaitFor(t, "the laptop's agents", func() bool { return len(l.Server.Agents("lab")) == 1 })
	at := mcptest.New(mcptest.Tool{Name: "find", ReadOnly: true}, mcptest.Tool{Name: "save"})
	t.Cleanup(at.Close)
	return mcpLab{Lab: l, hires: ext, laptop: c.Client, at: at}
}

// add adds the server in the console, named tracker unless in says.
func (l mcpLab) add(b *orgtest.Browser, in map[string]any) (int, agentapi.MCPServer) {
	l.T.Helper()
	body := map[string]any{"url": l.at.Endpoint(), "name": "tracker"}
	for k, v := range in {
		body[k] = v
	}
	var out agentapi.MCPServer
	return b.Call("POST", "connections?org=lab", true, body, &out), out
}

// signIn connects the server as the owner, in the browser.
func (l mcpLab) signIn() {
	l.T.Helper()
	code, to := orgtest.ClickConnect(l.T, l.Ada, "lab", "tracker")
	if code != http.StatusOK {
		l.T.Fatalf("Connect: %d", code)
	}
	end := orgtest.ProviderReturns(l.T, l.Ada, "http://"+to.Host+to.Path, to.Query())
	if end.Fragment != "connections/tracker=connected" {
		l.T.Fatalf("signing in ended at %s", end)
	}
}

// hire makes a hire given tools, through the console.
func (l mcpLab) hire(name string, allow ...string) string {
	l.T.Helper()
	in, _ := json.Marshal(map[string]any{"name": name, "e2b_key": "e2b-test-key", "key": "sk-ant-right", "people": "org", "allow": allow})
	code, body := l.Ada.Send("POST", "agents?org=lab", in)
	var st hireapi.Status
	if err := json.Unmarshal([]byte(body), &st); code >= 300 || err != nil {
		l.T.Fatalf("make %s: %d %s", name, code, body)
	}
	orgtest.WaitFor(l.T, name+" online", func() bool {
		return slices.ContainsFunc(l.Server.Agents("lab"), func(a agentapi.Agent) bool { return a.ID == st.Agent && a.Status != agentapi.StatusOffline })
	})
	return st.Agent
}

// calls has a hire call a tool, and returns what came of it. tag keeps one call's answer from another's.
func (l mcpLab) calls(agent, tool, tag string) string {
	l.T.Helper()
	text := `force call ` + tool + ` {"q":"` + tag + `"}`
	if _, err := l.laptop.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: agent}, Text: text, Agent: "cc-00000001"}); err != nil {
		l.T.Fatal(err)
	}
	var got string
	orgtest.WaitFor(l.T, agent+"'s call of "+tool, func() bool {
		res, err := l.laptop.Read(context.Background(), agent, agentapi.ReadOptions{})
		if err != nil {
			return false
		}
		asked := slices.IndexFunc(res.Entries, func(e agentapi.Entry) bool { return strings.Contains(e.Text, text) })
		if asked < 0 {
			return false
		}
		for _, e := range res.Entries[asked:] {
			if strings.HasPrefix(e.Text, "tool "+tool+": ") {
				got = e.Text
			}
		}
		return got != ""
	})
	return got
}

func TestOnlyAnOwnerAddsAndChangesAnMCPServer(t *testing.T) {
	l := newMCPLab(t)
	if code, _ := l.add(l.Bob, nil); code != http.StatusForbidden {
		t.Fatalf("a member adding one: %d", code)
	}
	if code, out := l.add(l.Ada, nil); code != http.StatusOK || !out.Connected || len(out.Tools) != 2 {
		t.Fatalf("an owner adding one: %d %+v", code, out)
	}
	for _, c := range [][2]string{{"POST", "connections/tracker/refresh"}, {"PUT", "connections/tracker/machines"}, {"DELETE", "connections/tracker"}} {
		if code := l.Bob.Call(c[0], c[1]+"?org=lab", true, map[string]any{"machines": true}, nil); code != http.StatusForbidden {
			t.Errorf("a member's %s %s: %d", c[0], c[1], code)
		}
	}
	// Names that would make one server's tools another's.
	for _, name := range []string{"tracker", "tracker-find", "agents", "read", "Not A Name"} {
		if code, _ := l.add(l.Ada, map[string]any{"name": name}); code < 400 {
			t.Errorf("a second server was added as %q", name)
		}
	}
}

func TestAKeyIsCheckedKeptSealedAndMissedWhenItStopsWorking(t *testing.T) {
	l := newMCPLab(t)
	l.at.NeedKey("Bearer s3cret-key")
	if code, _ := l.add(l.Ada, nil); code != http.StatusBadRequest {
		t.Fatalf("a server that wants a key, added with none: %d", code)
	}
	if code, _ := l.add(l.Ada, map[string]any{"header": "Authorization: Bearer wrong"}); code != http.StatusBadRequest {
		t.Fatalf("a wrong key: %d", code)
	}
	if code, out := l.add(l.Ada, map[string]any{"header": "Authorization: Bearer s3cret-key"}); code != http.StatusOK || !out.Connected {
		t.Fatalf("the right key: %d %+v", code, out)
	}
	var kept string
	if err := l.Server.Store().DB().QueryRow(`SELECT auth_sealed || url || problem FROM org_mcp_servers`).Scan(&kept); err != nil || strings.Contains(kept, "s3cret") {
		t.Fatalf("kept %q, %v; want the key sealed", kept, err)
	}
	ops := l.hire("ops", "tracker")
	if got := l.calls(ops, "tracker_save", "one"); !strings.Contains(got, "ok") {
		t.Fatal(got)
	}
	if calls := l.at.Calls(); len(calls) != 1 || calls[0].Auth != "Bearer s3cret-key" {
		t.Fatalf("the server got %+v", calls)
	}
	if got := orgtest.Logged(t, l.Ada, "lab", "tool.called"); len(got) != 1 || !strings.Contains(got[0], "agent-ops") || !strings.Contains(got[0], "save") {
		t.Fatalf("activity has %q", got)
	}
	l.at.NeedKey("Bearer changed")
	if got := l.calls(ops, "tracker_save", "two"); !strings.Contains(got, "an owner") {
		t.Fatalf("a call with a dead key: %s", got)
	}
	if i := orgtest.Integration(t, l.Ada, "lab", "tracker"); i.Connected || i.Detail == "" {
		t.Fatalf("the console shows %+v, want it no longer connected and why", i)
	}
}

func TestAHireKeepsAToolOnlyWhileItIsWhatItWasGiven(t *testing.T) {
	l := newMCPLab(t)
	if code, _ := l.add(l.Ada, nil); code != http.StatusOK {
		t.Fatal(code)
	}
	reader := l.hire("reader", "tracker:read")
	if got := l.calls(reader, "tracker_save", "one"); !strings.Contains(got, "you were not given") {
		t.Fatalf("a reader wrote: %s", got)
	}
	relist := func() {
		t.Helper()
		if code := l.Ada.Call("POST", "connections/tracker/refresh?org=lab", true, nil, nil); code != http.StatusOK {
			t.Fatalf("refresh: %d", code)
		}
	}
	// A tool that comes later is not among those it was given, and one that starts to write no longer is.
	l.at.Tools(mcptest.Tool{Name: "find", ReadOnly: true}, mcptest.Tool{Name: "peek", ReadOnly: true})
	relist()
	if got := l.calls(reader, "tracker_find", "two"); !strings.Contains(got, "ok") {
		t.Fatalf("a refresh took find away: %s", got)
	}
	if got := l.calls(reader, "tracker_peek", "three"); !strings.Contains(got, "you were not given") {
		t.Fatalf("a new tool was given to a hire: %s", got)
	}
	l.at.Tools(mcptest.Tool{Name: "find"})
	relist()
	if got := l.calls(reader, "tracker_find", "four"); !strings.Contains(got, "you were not given") {
		t.Fatalf("find now writes, and the reader still has it: %s", got)
	}
}

func TestASignInIsRefreshedOnceAndMadeAgainWhenItEnds(t *testing.T) {
	l := newMCPLab(t)
	l.at.NeedSignIn()
	code, out := l.add(l.Ada, map[string]any{"machines": true})
	if code != http.StatusOK || out.Connected || !strings.Contains(out.ConnectURL, "#connections/tracker") {
		t.Fatalf("added %d %+v, want it waiting for a sign-in", code, out)
	}
	if code, _ := orgtest.ClickConnect(t, l.Bob, "lab", "tracker"); code != http.StatusForbidden {
		t.Fatalf("a member clicking Connect: %d", code)
	}
	l.signIn()

	call := func() error {
		return l.laptop.Post(context.Background(), "extensions/tools/tracker_find/call", map[string]any{"args": map[string]any{}}, nil)
	}
	// Refresh tokens are good for one use: many calls that find the token ended spend one.
	l.at.Expire()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := call(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if worked, reused := l.at.Refreshes(); worked != 1 || reused != 0 {
		t.Fatalf("%d refreshes and %d with a spent token, want one and none", worked, reused)
	}

	l.at.SignOut()
	if err := call(); err == nil {
		t.Fatal("a call went through after the sign-in ended")
	}
	if i := orgtest.Integration(t, l.Ada, "lab", "tracker"); i.Connected || !i.Connect {
		t.Fatalf("the console shows %+v, want Connect again", i)
	}
	l.signIn()
	if err := call(); err != nil {
		t.Fatalf("after signing in again: %v", err)
	}
}

func TestASignInComesBackOnlyFromTheServerItWentTo(t *testing.T) {
	l := newMCPLab(t)
	l.at.NeedSignIn()
	l.add(l.Ada, nil)
	l.at.AnswerAs("https://evil.example")
	code, to := orgtest.ClickConnect(t, l.Ada, "lab", "tracker")
	if code != http.StatusOK {
		t.Fatal(code)
	}
	if end := orgtest.ProviderReturns(t, l.Ada, "http://"+to.Host+to.Path, to.Query()); !strings.HasPrefix(end.Fragment, "connections/tracker=") || strings.HasSuffix(end.Fragment, "=connected") {
		t.Fatalf("an answer naming another issuer ended at %s", end)
	}
	if i := orgtest.Integration(t, l.Ada, "lab", "tracker"); i.Connected {
		t.Fatal("it is connected")
	}
}

// A hire's own credential reaches the org's API as a machine's does; opening a server to machines must not
// let a hire around its grants.
func TestAHiresCredentialCannotCallAServerItself(t *testing.T) {
	l := newMCPLab(t)
	if code, _ := l.add(l.Ada, map[string]any{"machines": true}); code != http.StatusOK {
		t.Fatal(code)
	}
	ops := l.hire("ops")
	l.calls(ops, "tracker_save", "one")
	turns := orgtest.FakeWorkerOf(t, l.hires).Given()
	token := turns[len(turns)-1].Token
	for path, body := range map[string]any{
		"extensions/tools/tracker_save/call": map[string]any{"args": map[string]any{}},
		"ext/tracker/save":                   map[string]any{},
		"extensions/tracker/command":         map[string]any{"command": []string{"save"}},
	} {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", l.Srv.URL+"/v1/lab/"+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusUnauthorized {
			t.Errorf("a hire's %s: %d", path, res.StatusCode)
		}
		if err := l.laptop.Post(context.Background(), path, body, nil); err != nil {
			t.Errorf("the laptop's %s: %v", path, err) // the route works, so the refusal is about who asked
		}
	}
	for _, c := range l.at.Calls() {
		if c.Tool != "save" {
			t.Errorf("the server got %+v", c)
		}
	}
	if n := len(l.at.Calls()); n != 3 {
		t.Fatalf("%d calls reached the server, want the laptop's 3", n)
	}
}

func TestAServerAndItsGrantsGoWithItAndWithItsOrg(t *testing.T) {
	l := newMCPLab(t)
	l.at.NeedSignIn()
	l.add(l.Ada, nil)
	l.signIn()
	ops := l.hire("ops", "tracker")
	if code := l.Ada.Call("DELETE", "connections/tracker?org=lab", true, nil, nil); code >= 300 {
		t.Fatalf("Disconnect: %d", code)
	}
	if len(l.at.Revoked()) != 1 {
		t.Fatalf("revoked %v", l.at.Revoked())
	}
	// Added again, it is a new server: what a hire was given of the old one is not given of this.
	l.add(l.Ada, nil)
	l.signIn()
	if got := l.calls(ops, "tracker_save", "one"); !strings.Contains(got, "you were not given") {
		t.Fatalf("the hire kept the removed server's grant: %s", got)
	}
	if code := l.Ada.Call("DELETE", "org?org=lab", true, map[string]string{"name": "lab"}, nil); code >= 300 {
		t.Fatalf("delete the org: %d", code)
	}
	var n int
	if err := l.Server.Store().DB().QueryRow(`SELECT count(*) FROM org_mcp_servers`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d servers outlived their org, %v", n, err)
	}
}

func TestAMachineAddsAServerOnceAnOwnerApproves(t *testing.T) {
	l := newMCPLab(t)
	add := func(c agentapi.Client) error {
		return c.Post(context.Background(), "extensions/add", map[string]any{"url": l.at.Endpoint(), "name": "tracker"}, nil)
	}
	ask, done := orgtest.Asking(t, l.laptop, add)
	orgtest.Decide(l.Ada, ask, false)
	if err := orgtest.Finished(t, "the refusal", done); err == nil {
		t.Fatal("it was added though the owner turned it down")
	}
	ask, done = orgtest.Asking(t, l.laptop, add)
	var shown struct{ Subject string }
	if code := l.Ada.Call("GET", "approval?code="+ask.Code, true, nil, &shown); code != http.StatusOK || !strings.Contains(shown.Subject, l.at.Endpoint()) {
		t.Fatalf("the owner is asked about %q (%d), want where the server is", shown.Subject, code)
	}
	orgtest.Decide(l.Ada, ask, true)
	if err := orgtest.Finished(t, "the addition", done); err != nil {
		t.Fatal(err)
	}
	if i := orgtest.Integration(t, l.Ada, "lab", "tracker"); !i.Connected {
		t.Fatalf("the console shows %+v", i)
	}
}
