package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// credentials is what b's saved credentials page shows.
func credentials(t *testing.T, b *browser, query string) hires.Credentials {
	t.Helper()
	var out hires.Credentials
	if code := b.call("GET", "agent-credentials?org=lab"+query, true, nil, &out); code != http.StatusOK {
		t.Fatalf("the saved credentials: %d", code)
	}
	return out
}

// kinds are the kinds of the saved credentials listed.
func kinds(items []hires.SavedItem) []string {
	out := []string{}
	for _, i := range items {
		out = append(out, i.Kind)
	}
	return out
}

// item is the saved credential of a kind, or one of no kind when there is none.
func item(items []hires.SavedItem, kind string) hires.SavedItem {
	for _, i := range items {
		if i.Kind == kind {
			return i
		}
	}
	return hires.SavedItem{}
}

// agentsState is the hires' saved state for the lab, as it is in the database.
func agentsState(t *testing.T, l lab) string {
	t.Helper()
	var saved string
	if err := l.server.store.db.QueryRow(`SELECT data FROM extension_state WHERE name = 'agents' AND org = 'lab'`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	return saved
}

// changeAgentsState changes the org's hires as they are in the database, only over what it read: a hire's
// server writing meanwhile, such as finishing a message, is not undone, and the change is made again on that.
func changeAgentsState(t *testing.T, l lab, change func(st map[string]any)) {
	t.Helper()
	for range 50 {
		was := agentsState(t, l)
		var st map[string]any
		if err := json.Unmarshal([]byte(was), &st); err != nil {
			t.Fatal(err)
		}
		change(st)
		data, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		res, err := l.server.store.db.Exec(`UPDATE extension_state SET data = ? WHERE name = 'agents' AND org = 'lab' AND data = ?`, string(data), was)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return
		}
	}
	t.Fatal("the hires' state kept changing while it was changed")
}

func TestAPersonConnectsWithDariOnceAndEveryAgentTheyMakeThinksWithIt(t *testing.T) {
	l, d, w := linkLab(t)
	callback := l.srv.URL + "/v1/agents/dari-link"
	gpt := "dari/model/openai/gpt-5.5"

	// Ada connects with Dari from her credentials, with no agent in hand.
	code, at := connectDariLink(t, l.ada, "~credentials")
	if code != http.StatusOK || at.Query().Get("keep") != "dari" {
		t.Fatalf("Connect With Dari from the credentials page: %d %s", code, at)
	}
	d.approve("c1", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, callback, url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}); end.Fragment != "credentials/dari=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	mine := credentials(t, l.ada, "&models")
	if !mine.Dari || mine.Mine == nil || !slices.Equal(kinds(*mine.Mine), []string{"dari-link"}) {
		t.Fatalf("Ada's credentials once connected: %+v", mine)
	}
	if got := item(*mine.Mine, "dari-link"); len(got.UsedBy) != 0 || !slices.ContainsFunc(got.Models, func(c hires.LinkChoice) bool { return c.ID == gpt }) {
		t.Fatalf("Ada's connection: %+v, want what Dari serves and no agent on it yet", got)
	}
	// Nobody else sees it, or is put on it.
	if theirs := credentials(t, l.bob, ""); theirs.Mine == nil || len(*theirs.Mine) != 0 || len(theirs.Org) != 0 {
		t.Fatalf("Bob's credentials: %+v, want none", theirs)
	}
	if code := l.bob.call("POST", "agents?org=lab", true, hires.Settings{Name: "bobs", Personal: true}, nil); code != http.StatusBadRequest {
		t.Fatalf("Bob making an agent with nothing saved: %d, want 400", code)
	}

	// An agent she makes with nothing but a name thinks with it: no approval at Dari, and no grant of its own.
	for _, in := range []hires.Settings{{Name: "scout"}, {Name: "adas", Personal: true}} {
		var made consoleAgent
		if code := l.ada.call("POST", "agents?org=lab", true, in, &made); code != http.StatusCreated {
			t.Fatalf("Ada making %s: %d", in.Name, code)
		}
		if made.Model != (hires.Model{Provider: "dari-link", Model: gpt}) || !made.OwnKey || made.KeyFrom != "Ada Lovelace" {
			t.Fatalf("%s: %+v own=%v from %q, want Ada's connection", in.Name, made.Model, made.OwnKey, made.KeyFrom)
		}
	}
	if strings.Count(agentsState(t, l), "dlk_") != 0 || strings.Contains(agentsState(t, l), `"key_sealed":"`+dariRefresh) {
		t.Fatal("a Dari Link token is stored in the clear")
	}
	// One with a key of its own is moved onto it by asking.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", KeySaved: true, Model: hires.Model{Provider: "dari-link"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada putting ops on her connection: %d", code)
	}
	if used := item(*credentials(t, l.ada, "").Mine, "dari-link").UsedBy; !slices.Equal(used, []string{"adas", "ops", "scout"}) {
		t.Fatalf("the agents on Ada's connection: %v", used)
	}
	say(t, l, "what shipped today?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0]; !strings.HasPrefix(got.Key, "dlk_at_") || got.Model != (workerModel{Provider: "dari-link", Model: gpt, BaseURL: d.URL + "/v1"}) {
		t.Fatalf("the worker was given %+v", got)
	}

	// Bob, an owner or not, can't move an agent onto Ada's connection: he has none of his own.
	if code := l.bob.call("POST", "agents?org=lab", true, hires.Settings{Name: "bobs", Personal: true, Model: hires.Model{Provider: "dari-link"}}, nil); code != http.StatusCreated {
		t.Fatalf("Bob making an agent on Dari Link: %d", code)
	}
	if bobs := consoleAgents(t, l.bob)["bobs"]; bobs.OwnKey || bobs.KeyFrom != "" {
		t.Fatalf("Bob's agent: own=%v from %q, want not connected", bobs.OwnKey, bobs.KeyFrom)
	}

	// Removing an agent leaves the connection to the others.
	if code := l.ada.call("DELETE", "agents/scout?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada removing scout: %d", code)
	}
	if d.wasRevoked(dariRefresh) {
		t.Fatal("removing one agent ended Ada's connection")
	}
	// She ends it in her credentials: Dari is told, and the agents on it say where to connect again. A
	// connection she had started again and not finished does not bring it back.
	_, again := connectDariLink(t, l.ada, "~credentials")
	if code := l.ada.call("DELETE", "agent-credentials/mine/dari-link?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada removing her connection: %d", code)
	}
	waitFor(t, "the grant to be revoked", func() bool { return d.wasRevoked(dariRefresh) })
	d.approve("c-late", again.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, callback, url.Values{"code": {"c-late"}, "state": {again.Query().Get("state")}}); end.Fragment != "credentials/dari=expired" {
		t.Fatalf("a connection started before Ada removed hers, finished after: %s", end)
	}
	if left := credentials(t, l.ada, ""); left.Mine == nil || slices.Contains(kinds(*left.Mine), "dari-link") {
		t.Fatalf("Ada's credentials after she removed her connection: %+v", left)
	}
	say(t, l, "and tomorrow?")
	failedWith(t, l, "Connect Subscription under Credentials")
	if ops := consoleAgents(t, l.ada)["ops"]; ops.OwnKey {
		t.Fatalf("ops after Ada ended her connection: %+v, want not connected", ops.Status)
	}
}

// An agent connected before connections were a person's has a grant of its own, sealed on it, and thinks with
// it until someone connects it again: then it is on that person's, and its own is ended.
func TestAConnectionRemovedWhileDariIsAskedIsNotBroughtBack(t *testing.T) {
	l, d, _ := linkLab(t)
	callback := l.srv.URL + "/v1/agents/dari-link"
	_, at := connectDariLink(t, l.ada, "~credentials")
	d.approve("c1", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, callback, url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}); end.Fragment != "credentials/dari=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}

	// She connects again, and removes her connection while Dari is still answering for the new one.
	_, again := connectDariLink(t, l.ada, "~credentials")
	d.approve("c2", again.Query().Get("code_challenge"))
	removed := 0
	d.set(func(d *fakeDari) {
		d.trading = func() {
			removed = l.ada.call("DELETE", "agent-credentials/mine/dari-link?org=lab", true, nil, nil)
		}
	})
	end := providerReturns(t, l.ada, callback, url.Values{"code": {"c2"}, "state": {again.Query().Get("state")}})
	if removed != http.StatusOK {
		t.Fatalf("Ada removing her connection while Dari was asked: %d", removed)
	}
	if end.Fragment != "credentials/dari=expired" {
		t.Fatalf("a connection removed while Dari was asked: %s, want it not kept", end)
	}
	if left := credentials(t, l.ada, ""); left.Mine == nil || slices.Contains(kinds(*left.Mine), "dari-link") {
		t.Fatalf("Ada's credentials after she removed her connection: %+v", left)
	}
	if strings.Contains(agentsState(t, l), `"link_start"`) {
		t.Fatal("a start that came to nothing is still saved")
	}

	// The same state finishes nothing a second time, and connecting afresh works as before.
	_, anew := connectDariLink(t, l.ada, "~credentials")
	d.approve("c3", anew.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, callback, url.Values{"code": {"c3"}, "state": {anew.Query().Get("state")}}); end.Fragment != "credentials/dari=connected" {
		t.Fatalf("Ada connecting afresh: %s", end)
	}
	if end := providerReturns(t, l.ada, callback, url.Values{"code": {"c3"}, "state": {anew.Query().Get("state")}}); end.Fragment != "credentials/dari=expired" {
		t.Fatalf("the same state a second time: %s", end)
	}
	if strings.Contains(agentsState(t, l), `"link_start"`) {
		t.Fatal("a start that was finished is still saved")
	}
}

func TestAnAgentWithAGrantOfItsOwnKeepsItUntilItIsConnectedAgain(t *testing.T) {
	l, d, w := linkLab(t)
	if end := linkConnected(t, l, d, "c1"); end != "hires/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	// As it was saved then: the grant on the agent, and nothing in anyone's credentials.
	var st map[string]any
	if err := json.Unmarshal([]byte(agentsState(t, l)), &st); err != nil {
		t.Fatal(err)
	}
	ops := st["agents"].(map[string]any)["ops"].(map[string]any)
	var grant string
	for _, cr := range st["creds"].(map[string]any) {
		grant = cr.(map[string]any)["link"].(string)
	}
	ops["key_sealed"] = grant
	delete(ops, "model_from")
	delete(st, "creds")
	b, _ := json.Marshal(st)
	if _, err := l.server.store.db.Exec(`UPDATE extension_state SET data = ? WHERE name = 'agents' AND org = 'lab'`, string(b)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ops to be read as it was saved", func() bool {
		a := consoleAgents(t, l.ada)["ops"]
		return a.OwnKey && a.KeyFrom == ""
	})
	if mine := credentials(t, l.ada, ""); len(*mine.Mine) != 0 {
		t.Fatalf("Ada's credentials: %+v, want none", *mine.Mine)
	}
	say(t, l, "what shipped today?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0]; !strings.HasPrefix(got.Key, "dlk_at_") {
		t.Fatalf("the worker was given %+v", got)
	}
	// Connected again, the grant is Ada's, and the one it had to itself is ended at Dari.
	if end := linkConnected(t, l, d, "c2"); end != "hires/ops/model=connected" {
		t.Fatalf("Ada reconnecting ops: %s", end)
	}
	waitFor(t, "the grant it had to itself to be revoked", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.revoked) == 1
	})
	if a := consoleAgents(t, l.ada)["ops"]; !a.OwnKey || a.KeyFrom != "Ada Lovelace" {
		t.Fatalf("ops connected again: own=%v from %q, want Ada's connection", a.OwnKey, a.KeyFrom)
	}
	if used := item(*credentials(t, l.ada, "").Mine, "dari-link").UsedBy; !slices.Equal(used, []string{"ops"}) {
		t.Fatalf("the agents on Ada's connection: %v", used)
	}
}

// A grant on the agent itself is refreshed as it is kept now, not as the agent was read before: refreshes at
// once from its Model tab and its message, at a Dari that turns the token over each time, refuse none and leave
// it connected.
func TestAnAgentsOwnGrantRefreshedAtOnceStaysConnected(t *testing.T) {
	l, d, w := linkLab(t)
	if end := linkConnected(t, l, d, "c1"); end != "hires/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	changeAgentsState(t, l, func(st map[string]any) {
		ops := st["agents"].(map[string]any)["ops"].(map[string]any)
		for _, cr := range st["creds"].(map[string]any) {
			ops["key_sealed"] = cr.(map[string]any)["link"].(string)
		}
		delete(ops, "model_from")
		delete(st, "creds")
	})
	waitFor(t, "ops to be read as it was saved", func() bool {
		a := consoleAgents(t, l.ada)["ops"]
		return a.OwnKey && a.KeyFrom == ""
	})
	d.set(func(d *fakeDari) { d.rotate = true })
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Go(func() { codes[i] = l.ada.call("GET", "agents/ops/link-models?org=lab", true, nil, nil) })
	}
	say(t, l, "while its Model tab asks")
	wg.Wait()
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("its Model tab asking what it may think with, %d: %d", i, code)
		}
	}
	if a := consoleAgents(t, l.ada)["ops"]; !a.OwnKey {
		t.Fatalf("ops after refreshes at once: %+v", a.Status)
	}
}

// Refreshes of one person's connection at once, from the console and a hire's message, take turns: a Dari that
// turns the token over at every refresh refuses none of them for the token another just replaced, and the
// connection stays.
func TestAPersonsConnectionRefreshedAtOnceStaysConnected(t *testing.T) {
	l, d, w := linkLab(t)
	if end := linkConnected(t, l, d, "c1"); end != "hires/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	d.set(func(d *fakeDari) { d.rotate = true })
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Go(func() {
			var out hires.Credentials
			codes[i] = l.ada.call("GET", "agent-credentials?org=lab&models", true, nil, &out)
			if out.Mine == nil {
				codes[i] = -1
			} else if link := item(*out.Mine, "dari-link"); link.Kind == "" || link.Failed != "" {
				codes[i] = -1
			}
		})
	}
	say(t, l, "while the console asks")
	wg.Wait()
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("asking what the connection serves, %d: %d", i, code)
		}
	}
	if link := item(*credentials(t, l.ada, "&models").Mine, "dari-link"); link.Failed != "" || len(link.Models) == 0 {
		t.Fatalf("Ada's connection after refreshes at once: %+v", link)
	}
}

func TestSavedKeysMakeAnAgentThatIsGivenNothingButAName(t *testing.T) {
	ext := newAgents(t, "")
	ext.E2BKey = "" // every agent's computer is on a key the org brings
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	make := func(b *browser, in hires.Settings) (int, consoleAgent) {
		var made consoleAgent
		return b.call("POST", "agents?org=lab", true, in, &made), made
	}

	// With nothing saved, an agent is asked for its keys, as before.
	if code, _ := make(l.ada, hires.Settings{Name: "ops"}); code != http.StatusBadRequest {
		t.Fatalf("making ops with nothing saved: %d, want 400", code)
	}
	// Only an owner saves the org's, and a key is tried before it is kept.
	save := func(b *browser, in hires.SaveCredentials) (int, hires.Credentials) {
		var out hires.Credentials
		return b.call("PUT", "agent-credentials?org=lab", true, in, &out), out
	}
	if code, _ := save(l.bob, hires.SaveCredentials{Org: true, Key: "sk-ant-right"}); code != http.StatusForbidden {
		t.Fatalf("Bob saving the org's key: %d, want 403", code)
	}
	if code, _ := save(l.ada, hires.SaveCredentials{Org: true, Key: "sk-ant-wrong"}); code != http.StatusBadGateway {
		t.Fatalf("saving a key its provider refuses: %d, want 502", code)
	}
	if code, _ := save(l.ada, hires.SaveCredentials{Org: true, E2BKey: "e2b-wrong"}); code != http.StatusBadRequest {
		t.Fatalf("saving a key E2B refuses: %d, want 400", code)
	}
	code, saved := save(l.ada, hires.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"})
	if code != http.StatusOK || !slices.Equal(kinds(saved.Org), []string{"anthropic", "e2b"}) || item(saved.Org, "anthropic").Model != "claude-sonnet-5-5" || !saved.CanOrg {
		t.Fatalf("Ada saving the org's keys: %d %+v", code, saved)
	}
	if raw := agentsState(t, l); strings.Contains(raw, "sk-ant-right") || strings.Contains(raw, "e2b-org-key") {
		t.Fatal("a saved key is stored in the clear")
	}

	// Now a name is all the org's agent takes, and it holds no key of its own.
	code, ops := make(l.ada, hires.Settings{Name: "ops"})
	if code != http.StatusCreated || ops.Model != (hires.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}) || !ops.OwnKey || ops.KeyFrom != "org" || !ops.Sandbox || !ops.OwnE2B || ops.E2BFrom != "org" {
		t.Fatalf("ops made with a name alone: %d %+v", code, ops.Status)
	}
	if raw := agentsState(t, l); strings.Contains(raw, `"key_sealed"`) || strings.Contains(raw, `"e2b_sealed"`) {
		t.Fatalf("ops has keys of its own: %s", raw)
	}
	say(t, l, "run: echo one")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0]; got.Key != "sk-ant-right" {
		t.Fatalf("the worker was given %+v, want the org's saved key", got)
	}
	// Another model of the provider takes no key, and a provider with nothing saved still does.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", Model: hires.Model{Model: "claude-opus-5-5"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada picking another Anthropic model for ops: %d", code)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", Model: hires.Model{Provider: "openai"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("Ada picking a provider nothing is saved for: %d, want 400", code)
	}
	if a := consoleAgents(t, l.ada)["ops"]; a.Model.Model != "claude-opus-5-5" || a.KeyFrom != "org" {
		t.Fatalf("ops: %+v from %q", a.Model, a.KeyFrom)
	}

	// A person's own agent takes only that person's saved keys, never the org's.
	if code, _ := make(l.bob, hires.Settings{Name: "bobs", Personal: true}); code != http.StatusBadRequest {
		t.Fatalf("Bob making his own agent with only the org's keys saved: %d, want 400", code)
	}
	if code, out := save(l.bob, hires.SaveCredentials{Key: "sk-ant-right", E2BKey: "e2b-bob-key"}); code != http.StatusOK || out.Mine == nil || len(*out.Mine) != 2 || out.CanOrg {
		t.Fatalf("Bob saving his own keys: %d %+v", code, out)
	}
	if code, bobs := make(l.bob, hires.Settings{Name: "bobs", Personal: true}); code != http.StatusCreated || bobs.KeyFrom != "Bob" || bobs.E2BFrom != "Bob" {
		t.Fatalf("Bob's own agent: %d from %q and %q, want his keys", code, bobs.KeyFrom, bobs.E2BFrom)
	}
	if used := item(credentials(t, l.ada, "").Org, "anthropic").UsedBy; !slices.Equal(used, []string{"ops"}) {
		t.Fatalf("the agents on the org's key: %v", used)
	}

	// A key taken away stops the agents on it, and their pages say why.
	if code := l.bob.call("DELETE", "agent-credentials/org/anthropic?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob removing the org's key: %d, want 403", code)
	}
	if code := l.ada.call("DELETE", "agent-credentials/org/anthropic?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada removing the org's key: %d", code)
	}
	if code := l.ada.call("DELETE", "agent-credentials/org/anthropic?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("removing it again: %d, want 404", code)
	}
	say(t, l, "and tomorrow?")
	failedWith(t, l, "saved anthropic key, which is gone")
	if a := consoleAgents(t, l.ada)["ops"]; a.OwnKey {
		t.Fatalf("ops once the org's key is gone: %+v", a.Status)
	}
	// Saved again, they carry on with no change to any of them.
	if code, _ := save(l.ada, hires.SaveCredentials{Org: true, Key: "sk-ant-right"}); code != http.StatusOK {
		t.Fatalf("Ada saving the org's key again: %d", code)
	}
	say(t, l, "and the day after?")
	waitFor(t, "ops to be given the next message", func() bool { return len(w.given()) == 2 })
}

func TestASavedKeyThatCannotBeReadIsNotAsIfNothingWereSaved(t *testing.T) {
	ext := newAgents(t, "")
	ext.Key = "sk-ant-right" // the server has a model of its own, which a hire with nothing saved thinks with
	l := newLab(t, ext)
	var out hires.Credentials
	if code := l.ada.call("PUT", "agent-credentials?org=lab", true, hires.SaveCredentials{Key: "sk-ant-right"}, &out); code != http.StatusOK {
		t.Fatalf("Ada saving her key: %d", code)
	}
	// The key as it is kept can no longer be opened.
	var st map[string]any
	if err := json.Unmarshal([]byte(agentsState(t, l)), &st); err != nil {
		t.Fatal(err)
	}
	spoiled := 0
	for _, cr := range st["creds"].(map[string]any) {
		for _, k := range cr.(map[string]any)["keys"].(map[string]any) {
			k.(map[string]any)["sealed"] = "not-sealed-by-this-server"
			spoiled++
		}
	}
	data, err := json.Marshal(st)
	if err != nil || spoiled != 1 {
		t.Fatalf("spoiling Ada's saved key: %d keys, %v", spoiled, err)
	}
	if _, err := l.server.store.db.Exec(`UPDATE extension_state SET data = ? WHERE name = 'agents' AND org = 'lab'`, string(data)); err != nil {
		t.Fatal(err)
	}

	// A hire given only a name is not made on the server's model in its place, and neither is one asked onto
	// what is saved.
	for _, in := range []hires.Settings{{Name: "scout"}, {Name: "scout", KeySaved: true}} {
		if code := l.ada.call("POST", "agents?org=lab", true, in, nil); code != http.StatusInternalServerError {
			t.Fatalf("making scout (saved=%v) on a saved key that cannot be read: %d, want 500", in.KeySaved, code)
		}
	}
	if _, made := consoleAgents(t, l.ada)["scout"]; made {
		t.Fatal("scout was made though its saved key could not be read")
	}
	// Bob, who has nothing saved, is not held up by Ada's.
	if code := l.bob.call("POST", "agents?org=lab", true, hires.Settings{Name: "bobs", Personal: true}, nil); code != http.StatusCreated {
		t.Fatalf("Bob making a hire on the server's model: %d, want 201", code)
	}
}

func TestAnAgentIsMovedOntoSavedKeysAndItsComputerGoesWithItsAccount(t *testing.T) {
	ext := newAgents(t, "")
	worker := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: "e2b-org-key"}, nil); code != http.StatusCreated {
		t.Fatalf("making ops with keys of its own: %d", code)
	}
	killed := func() int {
		worker.mu.Lock()
		defer worker.mu.Unlock()
		return len(worker.killed)
	}
	// Nothing is saved to move it onto.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", KeySaved: true}, nil); code != http.StatusBadRequest {
		t.Fatalf("moving ops onto saved keys with none saved: %d, want 400", code)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", E2BSaved: true}, nil); code != http.StatusBadRequest {
		t.Fatalf("moving ops's computer onto a saved key with none saved: %d, want 400", code)
	}
	if code := l.ada.call("PUT", "agent-credentials?org=lab", true, hires.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"}, nil); code != http.StatusOK {
		t.Fatalf("saving the org's keys: %d", code)
	}
	// The same E2B key, saved: its computer stays where it is.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", KeySaved: true, E2BSaved: true}, nil); code != http.StatusOK {
		t.Fatalf("moving ops onto the saved keys: %d", code)
	}
	if a := consoleAgents(t, l.ada)["ops"]; a.KeyFrom != "org" || a.E2BFrom != "org" || a.Model.Provider != "anthropic" || killed() != 0 {
		t.Fatalf("ops on the saved keys: %+v from %q and %q, %d computers thrown away", a.Model, a.KeyFrom, a.E2BFrom, killed())
	}
	// Given another account's key of its own, the computer in the saved one's account is thrown away.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", E2BKey: "e2b-other-key"}, nil); code != http.StatusOK {
		t.Fatalf("giving ops another E2B key: %d", code)
	}
	if a := consoleAgents(t, l.ada)["ops"]; a.E2BFrom != "" || !a.OwnE2B || killed() != 1 {
		t.Fatalf("ops on its own E2B key: from %q, %d computers thrown away, want 1", a.E2BFrom, killed())
	}
}

// A machine saves credentials as the person who added it does: their own with no approval, and the org's once
// an owner approves, as it makes the org's agents.
func TestAMachineSavesItsPersonsCredentialsAndAsksAnOwnerForTheOrgs(t *testing.T) {
	ext := newAgents(t, "")
	ext.E2BKey = ""
	l := newLab(t, ext)
	ctx := context.Background()
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	var out hires.Credentials
	if err := desk.Post(ctx, "agents/credentials/set", hires.SaveCredentials{Key: "sk-ant-right", E2BKey: "e2b-bob-key"}, &out); err != nil || out.Mine == nil || !slices.Equal(kinds(*out.Mine), []string{"anthropic", "e2b"}) || out.Name != "Bob" {
		t.Fatalf("Bob's machine saving his keys: %+v, %v", out, err)
	}
	var st hires.Status
	if err := desk.Post(ctx, "agents/create", hires.Settings{Name: "bobs", Personal: true}, &st); err != nil || st.KeyFrom != "Bob" || st.E2BFrom != "Bob" {
		t.Fatalf("Bob's machine making his agent with a name alone: %+v, %v", st, err)
	}
	// The org's waits for an owner.
	ask, done := asking(t, desk.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/credentials/set", hires.SaveCredentials{Org: true, Key: "sk-ant-right"}, nil)
	})
	if code := decide(l.ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("Ada approving the org's key: %d", code)
	}
	if err := finished(t, "saving the org's key", done); err != nil {
		t.Fatal(err)
	}
	if err := desk.Post(ctx, "agents/credentials/list", struct{}{}, &out); err != nil || !slices.Equal(kinds(out.Org), []string{"anthropic"}) {
		t.Fatalf("the credentials from Bob's machine: %+v, %v", out, err)
	}
	if err := desk.Post(ctx, "agents/credentials/remove", hires.RemoveCredentials{Kind: "e2b"}, &out); err != nil || !slices.Equal(kinds(*out.Mine), []string{"anthropic"}) {
		t.Fatalf("Bob's machine removing his E2B key: %+v, %v", out, err)
	}
	if err := desk.Post(ctx, "agents/credentials/remove", hires.RemoveCredentials{Kind: "e2b"}, nil); code(err) != "not_found" {
		t.Fatalf("removing it again: %v, want not_found", err)
	}
}

// The computers of the agents on a saved E2B key are in that key's account. Another key to the same account
// leaves them be; a key to another account, or the key going, throws them away while there is a key to do it with.
func TestTheComputersOfTheAgentsOnASavedE2BKeyGoWithItsAccount(t *testing.T) {
	ext := newAgents(t, "")
	ext.E2BKey = ""
	worker := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	killed := func() []string {
		worker.mu.Lock()
		defer worker.mu.Unlock()
		return slices.Clone(worker.killed)
	}
	save := func(key string) {
		t.Helper()
		if code := l.ada.call("PUT", "agent-credentials?org=lab", true, hires.SaveCredentials{Org: true, E2BKey: key}, nil); code != http.StatusOK {
			t.Fatalf("saving the org's E2B key %s: %d", key, code)
		}
	}
	if code := l.ada.call("PUT", "agent-credentials?org=lab", true, hires.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"}, nil); code != http.StatusOK {
		t.Fatalf("saving the org's keys: %d", code)
	}
	for _, name := range []string{"ops", "docs"} {
		if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: name}, nil); code != http.StatusCreated {
			t.Fatalf("making %s: %d", name, code)
		}
	}
	// One with a key of its own is on no saved key, and nothing here is its business.
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "own", E2BKey: "e2b-own-key"}, nil); code != http.StatusCreated {
		t.Fatalf("making own: %d", code)
	}

	// The same key again, and another key to the same account: every computer stays.
	save("e2b-org-key")
	save("e2b-org-key-rotated")
	if got := killed(); len(got) != 0 {
		t.Fatalf("a key to the same account threw away %v", got)
	}
	// A key to another account: both move there, and the computers they had are thrown away with the key that
	// reaches them.
	save("e2b-other-key")
	got := killed()
	if len(got) != 2 || !strings.HasSuffix(got[0], " in e2b-org-key-rotated") || !strings.HasSuffix(got[1], " in e2b-org-key-rotated") || got[0] == got[1] {
		t.Fatalf("a key to another account threw away %v, want ops's and docs's in the account they were in", got)
	}
	// The key going takes their computers too: nothing could reach them after.
	if code := l.ada.call("DELETE", "agent-credentials/org/e2b?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing the org's E2B key: %d", code)
	}
	if got := killed(); len(got) != 4 || !strings.HasSuffix(got[2], " in e2b-other-key") || !strings.HasSuffix(got[3], " in e2b-other-key") {
		t.Fatalf("removing the key threw away %v", got)
	}
	if a := consoleAgents(t, l.ada)["ops"]; a.E2BFrom != "org" {
		t.Fatalf("ops is on %q, want still the org's key, gone as it is", a.E2BFrom)
	}
}

// Asked for a provider's saved key by name, an agent is put on that one and no other: it keeps its model when
// the model is named too, and otherwise starts on the one the key was saved with.
func TestAnAgentIsPutOnTheSavedKeyThatIsNamed(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	for _, in := range []hires.SaveCredentials{{Org: true, Key: "sk-ant-right"}, {Key: "sk-proj-right", Model: hires.Model{Provider: "openai"}}} {
		if code := l.ada.call("PUT", "agent-credentials?org=lab", true, in, nil); code != http.StatusOK {
			t.Fatalf("saving %+v: %d", in, code)
		}
	}
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "own", Key: "sk-ant-right", Model: hires.Model{Model: "claude-opus-5-5"}}, nil); code != http.StatusCreated {
		t.Fatalf("making own: %d", code)
	}
	// Her own key was saved last, so with no provider named the org's agent would not be told which.
	put := func(in hires.Settings) consoleAgent {
		t.Helper()
		in.Name = "own"
		if code := l.ada.call("PUT", "agents/own?org=lab", true, in, nil); code != http.StatusOK {
			t.Fatalf("putting own on %+v: %d", in.Model, code)
		}
		return consoleAgents(t, l.ada)["own"]
	}
	if a := put(hires.Settings{KeySaved: true, Model: hires.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}); a.KeyFrom != "org" || a.Model != (hires.Model{Provider: "anthropic", Model: "claude-opus-5-5"}) {
		t.Fatalf("own on the saved Anthropic key: %+v from %q, want the model it had on the org's key", a.Model, a.KeyFrom)
	}
	if a := put(hires.Settings{KeySaved: true, Model: hires.Model{Provider: "openai"}}); a.KeyFrom != "Ada Lovelace" || a.Model.Provider != "openai" || a.Model.Model == "" || a.Model.Model == "claude-opus-5-5" {
		t.Fatalf("own on the saved OpenAI key: %+v from %q, want Ada's key and the model it was saved with", a.Model, a.KeyFrom)
	}
}

// What a person saved is theirs while they are in the org. Once they leave it serves nothing, and it is deleted
// with the next change to anyone's credentials, their agents' computers with it. Back in the org they save
// again, and their agents are on it: a key to the account their computers are in keeps them.
func TestAPersonWhoLeavesTakesTheirSavedCredentials(t *testing.T) {
	ext := newAgents(t, "")
	ext.E2BKey = ""
	worker := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	killed := func() []string {
		worker.mu.Lock()
		defer worker.mu.Unlock()
		return slices.Clone(worker.killed)
	}
	save := func(b *browser, in hires.SaveCredentials) int {
		return b.call("PUT", "agent-credentials?org=lab", true, in, nil)
	}
	rejoin := func() {
		t.Helper()
		var link struct {
			URL string `json:"url"`
		}
		l.ada.call("POST", "people/invite?org=lab", true, nil, &link)
		if code := l.bob.call("POST", "join/"+path.Base(link.URL), true, nil, nil); code != http.StatusOK {
			t.Fatalf("Bob joining again: %d", code)
		}
	}
	if code := save(l.bob, hires.SaveCredentials{Key: "sk-ant-right", E2BKey: "e2b-bob-key"}); code != http.StatusOK {
		t.Fatalf("Bob saving his keys: %d", code)
	}
	if code := l.bob.call("POST", "agents?org=lab", true, hires.Settings{Name: "bobs", Personal: true}, nil); code != http.StatusCreated {
		t.Fatalf("Bob making bobs: %d", code)
	}

	// Gone, his keys serve nothing, though nothing has deleted them yet; back, he has none saved.
	if code := l.bob.call("POST", "leave?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("Bob leaving: %d", code)
	}
	if a := consoleAgents(t, l.ada)["bobs"]; a.OwnKey {
		t.Fatalf("bobs once Bob left has a key, from %q", a.KeyFrom)
	}
	rejoin()
	if mine := credentials(t, l.bob, ""); mine.Mine == nil || len(*mine.Mine) != 0 {
		t.Fatalf("Bob's credentials once back: %+v, want none", mine.Mine)
	}
	// Saving again puts bobs back on his keys. Another key to the same E2B account keeps its computer.
	if code := save(l.bob, hires.SaveCredentials{Key: "sk-ant-right", E2BKey: "e2b-bob-key-rotated"}); code != http.StatusOK {
		t.Fatalf("Bob saving his keys again: %d", code)
	}
	if a := consoleAgents(t, l.bob)["bobs"]; !a.OwnKey || a.KeyFrom != "Bob" || a.E2BFrom != "Bob" || len(killed()) != 0 {
		t.Fatalf("bobs once Bob saved again: own=%v from %q and %q, thrown away %v", a.OwnKey, a.KeyFrom, a.E2BFrom, killed())
	}

	// Gone again, the next change to anyone's credentials deletes his, and bobs's computer with them.
	if code := l.bob.call("POST", "leave?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("Bob leaving again: %d", code)
	}
	if code := save(l.ada, hires.SaveCredentials{Org: true, Key: "sk-ant-right"}); code != http.StatusOK {
		t.Fatalf("Ada saving the org's key: %d", code)
	}
	if got := killed(); len(got) != 1 || !strings.HasSuffix(got[0], " in e2b-bob-key-rotated") {
		t.Fatalf("thrown away %v, want bobs's computer in Bob's account", got)
	}
	// A key to another account, saved once he is back, has nothing left to throw away.
	rejoin()
	if code := save(l.bob, hires.SaveCredentials{E2BKey: "e2b-else-key"}); code != http.StatusOK {
		t.Fatalf("Bob saving another E2B key: %d", code)
	}
	if got := killed(); len(got) != 1 {
		t.Fatalf("thrown away %v, want nothing more", got)
	}
}

func TestARenamedHireIsConnectedWithDariUnderTheNameItHasNow(t *testing.T) {
	l, d, _ := linkLab(t)
	if code := l.ada.call("POST", "agents/ops/rename?org=lab", true, map[string]string{"new_name": "triage"}, nil); code != http.StatusOK {
		t.Fatalf("Ada renaming ops: %d", code)
	}
	// Its Model tab is under its new name, and so are the connection it starts and the way back from Dari.
	code, at := connectDariLink(t, l.ada, "triage")
	if code != http.StatusOK {
		t.Fatalf("Connect With Dari for triage: %d", code)
	}
	d.approve("c1", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}); end.Fragment != "hires/triage/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	if a := consoleAgents(t, l.ada)["triage"]; !a.OwnKey || a.KeyFrom != "Ada Lovelace" {
		t.Fatalf("triage once connected: own=%v from %q, want Ada's connection", a.OwnKey, a.KeyFrom)
	}
	// Her credentials say who is on the connection by the name it has now.
	if used := item(*credentials(t, l.ada, "").Mine, "dari-link").UsedBy; !slices.Equal(used, []string{"triage"}) {
		t.Fatalf("the agents on Ada's connection: %v", used)
	}
}
