package orgserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// makeKey makes an API key that can only look, in the console, as the person b is signed in as.
func (l lab) makeKey(b *browser, label string) Key { return l.makeKeyTo(b, label, canRead) }

func (l lab) makeKeyTo(b *browser, label, can string) Key {
	l.t.Helper()
	var k Key
	if code := b.call("POST", "keys?org=lab", true, map[string]string{"label": label, "can": can}, &k); code != http.StatusCreated || !strings.HasPrefix(k.Key, apiKeyPrefix) || k.Can != can {
		l.t.Fatalf("make a key: %d, %+v", code, k)
	}
	return k
}

// get calls the API with a key.
func (l lab) get(key, path string, out any) (int, http.Header) {
	l.t.Helper()
	req, _ := http.NewRequest("GET", l.srv.URL+path, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			l.t.Fatalf("GET %s: %s", path, body)
		}
	}
	return resp.StatusCode, resp.Header
}

// apiAgents are the agents and hires a key lists.
func (l lab) apiAgents(key, query string) []apiMember {
	l.t.Helper()
	return slices.DeleteFunc(l.members(key, query), func(m apiMember) bool { return m.Status == "" })
}

func (l lab) members(key, query string) []apiMember {
	l.t.Helper()
	var out struct {
		Members []apiMember `json:"members"`
	}
	if code, _ := l.get(key, "/v1/members"+query, &out); code != http.StatusOK {
		l.t.Fatalf("list members%s: %d", query, code)
	}
	return out.Members
}

func names(list []apiMember) string {
	var out []string
	for _, a := range list {
		out = append(out, a.Title)
	}
	return strings.Join(out, ", ")
}

func (f *fakeMachine) run(agents ...agentapi.Agent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agents = agents
}

func named(name, status string, a agentapi.Agent) agentapi.Agent {
	a.Name, a.Status = name, status
	return a
}

func TestAKeyListsTheOrgsAgentsAndMachines(t *testing.T) {
	l := newLab(t)
	desk := &fakeMachine{name: "desk"}
	tests := named("Fix the tests", "working", agent("desk", "cc-00000001", "/home/ada/app", agentapi.RoleMain, "", "2026-12-24T10:00:00Z"))
	tests.Location = &agentapi.Location{Mux: "tmux"}
	desk.run(tests,
		named("Search the code", "working", agent("desk", "cc-00000002", "/home/ada/app", agentapi.RoleSubagent, "desk/cc-00000001", "2026-12-24T10:00:00Z")),
		named("Write the docs", "idle", agent("desk", "cx-00000003", "/home/ada/docs", agentapi.RoleMain, "", "2026-12-24T11:00:00Z")))
	box := &fakeMachine{name: "bobbox"}
	box.run(named("Migrate billing", "blocked", agent("bobbox", "cc-00000004", "/home/bob/app", agentapi.RoleMain, "", "2026-12-24T09:00:00Z")))
	l.add(l.invite(l.ada), desk, agentapi.AcceptOrg)
	l.add(l.invite(l.bob), box, agentapi.AcceptOrg)
	key := l.makeKey(l.ada, "status board").Key
	waitFor(t, "every agent", func() bool { return len(l.apiAgents(key, "")) == 3 })

	// Who needs someone comes first, then who is busy; a subagent is its agent's own business.
	all := l.apiAgents(key, "")
	if got := names(all); got != "Migrate billing, Fix the tests, Write the docs" {
		t.Fatalf("agents = %s", got)
	}
	a := all[1]
	if !strings.HasPrefix(a.ID, "agent_") || a.Name != "desk/cc-00000001" || a.Agent.Harness != "claude" || a.Agent.Machine != "desk" || a.Agent.Folder != "app" ||
		a.Agent.Path != "/home/ada/app" || a.Agent.OpenIn != "tmux" || a.Owner == nil || a.Owner.Name != "Ada Lovelace" {
		t.Errorf("agent = %+v", a)
	}
	for query, want := range map[string]string{
		"?owner=me":                       "Fix the tests, Write the docs",
		"?owner=" + all[0].Owner.ID:       "Migrate billing",
		"?status=blocked,idle":            "Migrate billing, Write the docs",
		"?machine=desk&status=working":    "Fix the tests",
		"?folder=app":                     "Migrate billing, Fix the tests",
		"?folder=" + url.QueryEscape("/"): "",
	} {
		if got := names(l.apiAgents(key, query)); got != want {
			t.Errorf("agents%s = %s, want %s", query, got, want)
		}
	}
	if code, _ := l.get(key, "/v1/members?status=busy", nil); code != http.StatusBadRequest {
		t.Errorf("a status there is none of: %d", code)
	}

	var machines struct {
		Machines []apiMachine `json:"machines"`
	}
	l.get(key, "/v1/machines", &machines)
	if m := machines.Machines; len(m) != 2 || m[1].ID != "desk" || m[1].Status != "online" || m[1].Agents != 2 || m[1].Owner.Name != "Ada Lovelace" || m[0].Owner.Name != "Bob" {
		t.Errorf("machines = %+v", m)
	}
}

// What a program saved to follow an agent goes on naming it when the agent clears its context, and when its
// session is resumed in another process.
func TestAnAgentKeepsItsIDAcrossSessions(t *testing.T) {
	l := newLab(t)
	desk := &fakeMachine{name: "desk"}
	in := func(session, process string) agentapi.Agent {
		a := named(session, "idle", agent("desk", session, "/app", agentapi.RoleMain, "", ""))
		a.Process = process
		return a
	}
	desk.run(in("cc-00000001", "10-1"), in("cc-0000000a", "20-1"))
	l.add(l.invite(l.ada), desk, agentapi.AcceptOrg)
	key := l.makeKey(l.ada, "watch").Key
	id := func(session string) string {
		var got string
		waitFor(t, session, func() bool {
			for _, a := range l.apiAgents(key, "") {
				if a.Title == session {
					got = a.ID
				}
			}
			return got != ""
		})
		return got
	}
	first, other := id("cc-00000001"), id("cc-0000000a")
	if first == other {
		t.Fatal("two agents share an ID")
	}
	desk.run(in("cc-00000002", "10-1"), in("cc-0000000a", "20-1")) // /clear
	if got := id("cc-00000002"); got != first {
		t.Errorf("after /clear it is %s, not %s", got, first)
	}
	desk.run(in("cc-00000002", "30-1"), in("cc-0000000a", "20-1")) // resumed in a new process
	if got := id("cc-00000002"); got != first {
		t.Errorf("resumed, it is %s, not %s", got, first)
	}
	desk.run(in("cc-00000003", "30-1"), in("cc-00000002", "40-1"), in("cc-0000000a", "20-1")) // the old session goes on elsewhere
	waitFor(t, "the move", func() bool { return len(l.apiAgents(key, "")) == 3 })
	if got := id("cc-00000002"); got != first {
		t.Errorf("its session resumed elsewhere is %s, not %s", got, first)
	}
	if got := id("cc-00000003"); got == first || got == other {
		t.Errorf("a new session has the ID %s of another agent", got)
	}
	if got := id("cc-0000000a"); got != other {
		t.Errorf("the other agent is now %s, not %s", got, other)
	}

	// A machine that could not say which process holds an agent for a while does not leave two IDs that
	// follow one process.
	third := id("cc-00000003")
	desk.run(in("cc-00000004", ""))
	fourth := id("cc-00000004")
	desk.run(in("cc-00000004", "30-1"))
	waitFor(t, "the process", func() bool {
		l.apiAgents(key, "")
		rows, err := apiAgentRows(l.server.store.db, "lab")
		return err == nil && slices.ContainsFunc(rows, func(r *apiAgentRow) bool { return r.id == fourth && r.process == "30-1" })
	})
	desk.run(in("cc-00000005", "30-1"))
	if got := id("cc-00000005"); got != fourth || got == third {
		t.Errorf("after /clear it is %s, not %s", got, fourth)
	}

	// An agent gone for long gives its ID up, and one still running never does.
	if _, err := l.server.store.db.Exec(`UPDATE api_agents SET seen = 1`); err != nil {
		t.Fatal(err)
	}
	if got := id("cc-00000005"); got != fourth {
		t.Errorf("a running agent's ID was given up: %s, not %s", got, fourth)
	}
	if rows, err := apiAgentRows(l.server.store.db, "lab"); err != nil || len(rows) != 1 {
		t.Errorf("%d IDs are kept, %v", len(rows), err)
	}
}

func TestAKeyWorksOnlyWhileItsPersonIsInTheOrg(t *testing.T) {
	l := newLab(t)
	status := func(key string) int { code, _ := l.get(key, "/v1/members", nil); return code }
	mine, lost := l.makeKey(l.bob, "mine"), l.makeKey(l.bob, "lost")
	for _, bad := range []string{"", "cdk_", "cdk_nope", mine.ID, l.token} {
		if code := status(bad); code != http.StatusUnauthorized {
			t.Errorf("key %q: %d", bad, code)
		}
	}

	// A person lists their own keys, without the secrets, and nobody else's.
	list := func(b *browser) []Key {
		var out struct {
			Keys []Key `json:"keys"`
		}
		b.call("GET", "keys?org=lab", true, nil, &out)
		return out.Keys
	}
	if status(mine.Key) != http.StatusOK {
		t.Fatal("a new key does not work")
	}
	for _, k := range list(l.bob) {
		if k.Key != "" || (k.Used != 0) != (k.ID == mine.ID) {
			t.Errorf("listed %+v", k)
		}
	}
	if got := list(l.ada); len(got) != 0 {
		t.Errorf("Ada sees Bob's keys: %+v", got)
	}
	l.ada.call("DELETE", "keys/"+lost.ID+"?org=lab", true, nil, nil)
	if status(lost.Key) != http.StatusOK {
		t.Error("Ada revoked Bob's key")
	}
	l.bob.call("DELETE", "keys/"+lost.ID+"?org=lab", true, nil, nil)
	if status(lost.Key) != http.StatusUnauthorized || status(mine.Key) != http.StatusOK {
		t.Error("revoking a key ended the wrong one")
	}

	// Gone from the org, their keys go for good: joining again does not bring them back.
	bob := l.bob.me().User.ID
	if code := l.ada.call("DELETE", "people/"+bob+"?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("remove Bob: %d", code)
	}
	if status(mine.Key) != http.StatusUnauthorized {
		t.Error("a key works after its person left")
	}
	if err := l.server.store.AddPerson("lab", bob); err != nil {
		t.Fatal(err)
	}
	if status(mine.Key) != http.StatusUnauthorized {
		t.Error("a key came back with its person")
	}
}

func TestAKeyIsHeldToItsRate(t *testing.T) {
	var r apiRates
	now := time.Date(2026, 12, 24, 10, 0, 45, 0, time.UTC)
	for range apiRate {
		if _, ok := r.allow("a", now); !ok {
			t.Fatal("refused within the rate")
		}
	}
	if wait, ok := r.allow("a", now); ok || wait != 15*time.Second {
		t.Fatalf("past the rate: %v, wait %s", ok, wait)
	}
	if _, ok := r.allow("b", now); !ok {
		t.Error("one key's calls count against another's")
	}
	if _, ok := r.allow("a", now.Add(15*time.Second)); !ok {
		t.Error("refused in the next minute")
	}
}

// A hire is an agent like any other: the same key lists it, messages it and reads what it said.
func TestAHireIsAnAgentLikeAnyOther(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	key := l.makeKeyTo(l.ada, "board", canMessage).Key
	var id string
	waitFor(t, "ops in the list", func() bool {
		for _, a := range l.apiAgents(key, "") {
			if a.Kind == kindHire && a.Name == "ops" && strings.HasPrefix(a.ID, hirePrefix) {
				id = a.ID
			}
		}
		return id != ""
	})
	if status, out, _ := l.do(key, "POST", "/v1/messages", map[string]string{"to": id, "text": "status?"}); status != http.StatusOK {
		t.Fatalf("message: %d %v", status, out)
	}
	waitFor(t, "the question and the answer as events", func() bool {
		_, out, _ := l.do(key, "GET", "/v1/members/"+id+"/events", nil)
		events, _ := out["events"].([]any)
		var asked, answered bool
		for _, x := range events {
			e := x.(map[string]any)
			asked = asked || e["from"] == "user" && e["text"] == "status?"
			answered = answered || e["from"] == "self" && e["text"] == "handled: status?"
		}
		return asked && answered
	})
	got := workerOf(t, l.org).Given()[0].Text
	user := l.ada.me().User.ID
	full, _, _, err := l.server.resolveAgent("lab", id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, `<message source="api" thread="`+conversationID(user, full)+`"`) ||
		!strings.Contains(got, `sender="`+user+`"`) || !strings.Contains(got, `reply_to="ada" reply="false"`) || strings.Contains(got, key) {
		t.Fatalf("wrong API message metadata: %q", got)
	}
	// A different key from the same owner does not inherit this conversation.
	for _, can := range []string{canRead, canMessage, canStart} {
		other := l.makeKeyTo(l.ada, "another "+can, can).Key
		status, out, code := l.do(other, "GET", "/v1/members/"+id+"/events", nil)
		if raw, _ := json.Marshal(out); status != http.StatusOK || strings.Contains(string(raw), "status?") {
			t.Fatalf("%s key read another key's scoped input: %d %s %s", can, status, code, raw)
		}
	}
	var machines struct{ Machines []apiMachine }
	l.get(key, "/v1/machines", &machines)
	for _, m := range machines.Machines {
		if m.ID == "agent-ops" {
			t.Error("a hire is listed as a computer")
		}
	}
}

// Nobody is at the machine for a start from the API, so it opens only where the prompt sends itself.
func TestTheAPIStartsInAppsThatNeedNobody(t *testing.T) {
	for _, c := range []struct {
		harness, in string
		ok          bool
	}{
		{"claude", "tmux", true}, {"claude", "t3", true}, {"codex", "t3", true}, {"codex", "desktop", true},
		{"claude", "desktop", false}, {"claude", "conductor", false}, {"pi", "t3", false},
	} {
		in := apiStart{Machine: "desk", Harness: c.harness, Path: "/app", Prompt: "go", OpenIn: c.in}
		if _, wrong := in.request(); (wrong == "") != c.ok {
			t.Errorf("%s in %s: %q", c.harness, c.in, wrong)
		}
	}
}

// With nothing to say, T3 Code has no first message to send.
func TestAnAppNeedsAPromptToStartUnattended(t *testing.T) {
	if agentapi.StartsUnattended(agentapi.Claude, "t3", " ") || !agentapi.StartsUnattended(agentapi.Claude, "tmux", "") {
		t.Error("an app without a prompt, or a terminal without one, is judged wrongly")
	}
}
