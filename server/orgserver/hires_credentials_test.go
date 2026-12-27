package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
)

// credentials is what b's saved credentials page shows.
func credentials(t *testing.T, b *browser, query string) hireapi.Credentials {
	t.Helper()
	var out hireapi.Credentials
	if code := b.call("GET", "agent-credentials?org=lab"+query, true, nil, &out); code != http.StatusOK {
		t.Fatalf("the saved credentials: %d", code)
	}
	return out
}

// kinds are the kinds of the saved credentials listed.
func kinds(items []hireapi.SavedItem) []string {
	out := []string{}
	for _, i := range items {
		out = append(out, i.Kind)
	}
	return out
}

// item is the saved credential of a kind, or one of no kind when there is none.
func item(items []hireapi.SavedItem, kind string) hireapi.SavedItem {
	for _, i := range items {
		if i.Kind == kind {
			return i
		}
	}
	return hireapi.SavedItem{}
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

func TestSavedKeysMakeAnAgentThatIsGivenNothingButAName(t *testing.T) {
	ext := newAgents(t, "")
	ext.E2BKey = "" // every agent's computer is on a key the org brings
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	make := func(b *browser, in hireapi.Settings) (int, consoleAgent) {
		var made consoleAgent
		return b.call("POST", "agents?org=lab", true, in, &made), made
	}

	// With nothing saved, an agent is asked for its keys, as before.
	if code, _ := make(l.ada, hireapi.Settings{Name: "ops"}); code != http.StatusBadRequest {
		t.Fatalf("making ops with nothing saved: %d, want 400", code)
	}
	// Only an owner saves the org's, and a key is tried before it is kept.
	save := func(b *browser, in hireapi.SaveCredentials) (int, hireapi.Credentials) {
		var out hireapi.Credentials
		return b.call("PUT", "agent-credentials?org=lab", true, in, &out), out
	}
	if code, _ := save(l.bob, hireapi.SaveCredentials{Org: true, Key: "sk-ant-right"}); code != http.StatusForbidden {
		t.Fatalf("Bob saving the org's key: %d, want 403", code)
	}
	if code, _ := save(l.ada, hireapi.SaveCredentials{Org: true, Key: "sk-ant-wrong"}); code != http.StatusBadGateway {
		t.Fatalf("saving a key its provider refuses: %d, want 502", code)
	}
	if code, _ := save(l.ada, hireapi.SaveCredentials{Org: true, E2BKey: "e2b-wrong"}); code != http.StatusBadRequest {
		t.Fatalf("saving a key E2B refuses: %d, want 400", code)
	}
	code, saved := save(l.ada, hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"})
	if code != http.StatusOK || !slices.Equal(kinds(saved.Org), []string{"anthropic", "e2b"}) || item(saved.Org, "anthropic").Model != "" || !saved.CanOrg {
		t.Fatalf("Ada saving the org's keys: %d %+v", code, saved)
	}
	if raw := agentsState(t, l); strings.Contains(raw, "sk-ant-right") || strings.Contains(raw, "e2b-org-key") {
		t.Fatal("a saved key is stored in the clear")
	}

	// Now a name is all the org's agent takes, and it holds no key of its own.
	code, ops := make(l.ada, hireapi.Settings{Name: "ops"})
	if code != http.StatusCreated || ops.Model != (hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}) || !ops.OwnKey || ops.KeyFrom != "org" || !ops.Sandbox || !ops.OwnE2B || ops.E2BFrom != "org" {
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
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", Model: hireapi.Model{Model: "claude-opus-5-5"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada picking another Anthropic model for ops: %d", code)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "openai"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("Ada picking a provider nothing is saved for: %d, want 400", code)
	}
	if a := consoleAgents(t, l.ada)["ops"]; a.Model.Model != "claude-opus-5-5" || a.KeyFrom != "org" {
		t.Fatalf("ops: %+v from %q", a.Model, a.KeyFrom)
	}

	// A person's own agent takes only that person's saved keys, never the org's.
	if code, _ := make(l.bob, hireapi.Settings{Name: "bobs"}); code != http.StatusBadRequest {
		t.Fatalf("Bob making his own agent with only the org's keys saved: %d, want 400", code)
	}
	for _, b := range []*browser{l.ada, l.bob} {
		for _, in := range []hireapi.SaveCredentials{{Key: "sk-ant-right"}, {E2BKey: "e2b-bob-key"}} {
			if code, _ := save(b, in); code != http.StatusBadRequest {
				t.Fatalf("private save: %d", code)
			}
		}
	}
	if code, _ := make(l.bob, hireapi.Settings{Name: "bobs", Key: "sk-ant-right", E2BSaved: true}); code != http.StatusBadRequest {
		t.Fatalf("personal hire with saved sandbox: %d", code)
	}
	if code, bobs := make(l.bob, hireapi.Settings{Name: "bobs", Key: "sk-ant-right", E2BKey: "e2b-bob-key"}); code != http.StatusCreated || bobs.E2BFrom != "" || bobs.KeyFrom != "" {
		t.Fatalf("inline personal hire: %d", code)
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
	if code, _ := save(l.ada, hireapi.SaveCredentials{Org: true, Key: "sk-ant-right"}); code != http.StatusOK {
		t.Fatalf("Ada saving the org's key again: %d", code)
	}
	say(t, l, "and the day after?")
	waitFor(t, "ops to be given the next message", func() bool { return len(w.given()) == 2 })
}

func TestASavedKeyThatCannotBeReadIsNotAsIfNothingWereSaved(t *testing.T) {
	ext := newAgents(t, "")
	ext.Key = "sk-ant-right" // the server has a model of its own, which a hire with nothing saved thinks with
	l := newLab(t, ext)
	var out hireapi.Credentials
	if code := l.ada.call("PUT", "agent-credentials?org=lab", true, hireapi.SaveCredentials{Org: true, Key: "sk-ant-right"}, &out); code != http.StatusOK {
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
	for _, in := range []hireapi.Settings{{Name: "scout"}, {Name: "scout", KeySaved: true}} {
		if code := l.ada.call("POST", "agents?org=lab", true, in, nil); code != http.StatusInternalServerError {
			t.Fatalf("making scout (saved=%v) on a saved key that cannot be read: %d, want 500", in.KeySaved, code)
		}
	}
	if _, made := consoleAgents(t, l.ada)["scout"]; made {
		t.Fatal("scout was made though its saved key could not be read")
	}
	// Bob, who has nothing saved, is not held up by Ada's.
	if code := l.bob.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "bobs"}, nil); code != http.StatusCreated {
		t.Fatalf("Bob making a hire on the server's model: %d, want 201", code)
	}
}

func TestAnAgentIsMovedOntoSavedKeysAndItsComputerGoesWithItsAccount(t *testing.T) {
	ext := newAgents(t, "")
	worker := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "ops", Front: new(true), Key: "sk-ant-right", E2BKey: "e2b-org-key"}, nil); code != http.StatusCreated {
		t.Fatalf("making ops with keys of its own: %d", code)
	}
	killed := func() int {
		worker.mu.Lock()
		defer worker.mu.Unlock()
		return len(worker.killed)
	}
	// Nothing is saved to move it onto.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", KeySaved: true}, nil); code != http.StatusBadRequest {
		t.Fatalf("moving ops onto saved keys with none saved: %d, want 400", code)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", E2BSaved: true}, nil); code != http.StatusBadRequest {
		t.Fatalf("moving ops's computer onto a saved key with none saved: %d, want 400", code)
	}
	if code := l.ada.call("PUT", "agent-credentials?org=lab", true, hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"}, nil); code != http.StatusOK {
		t.Fatalf("saving the org's keys: %d", code)
	}
	// The same E2B key, saved: its computer stays where it is.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", KeySaved: true, E2BSaved: true}, nil); code != http.StatusOK {
		t.Fatalf("moving ops onto the saved keys: %d", code)
	}
	if a := consoleAgents(t, l.ada)["ops"]; a.KeyFrom != "org" || a.E2BFrom != "org" || a.Model.Provider != "anthropic" || killed() != 0 {
		t.Fatalf("ops on the saved keys: %+v from %q and %q, %d computers thrown away", a.Model, a.KeyFrom, a.E2BFrom, killed())
	}
	// Given another account's key of its own, the computer in the saved one's account is thrown away.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", E2BKey: "e2b-other-key"}, nil); code != http.StatusOK {
		t.Fatalf("giving ops another E2B key: %d", code)
	}
	if a := consoleAgents(t, l.ada)["ops"]; a.E2BFrom != "" || !a.OwnE2B || killed() != 1 {
		t.Fatalf("ops on its own E2B key: from %q, %d computers thrown away, want 1", a.E2BFrom, killed())
	}
}

func TestMachineKeySavesRequireOrgApproval(t *testing.T) {
	ext := newAgents(t, "")
	ext.E2BKey = ""
	l := newLab(t, ext)
	ctx := context.Background()
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	var out hireapi.Credentials
	if err := desk.Post(ctx, "agents/credentials/set", hireapi.SaveCredentials{Key: "sk-ant-right", E2BKey: "e2b-bob-key"}, &out); code(err) != "bad_request" {
		t.Fatalf("private key save: %v", err)
	}
	if err := desk.Post(ctx, "agents/credentials/connect", map[string]any{"kind": subChatGPT, "org": true}, nil); code(err) != "bad_request" {
		t.Fatalf("organization subscription: %v", err)
	}
	// The org's waits for an owner.
	ask, done := asking(t, desk.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/credentials/set", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right"}, nil)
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
	if err := desk.Post(ctx, "agents/credentials/remove", hireapi.RemoveCredentials{Kind: "anthropic"}, nil); code(err) != "not_found" {
		t.Fatalf("removing a private key removed org key: %v", err)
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
		if code := l.ada.call("PUT", "agent-credentials?org=lab", true, hireapi.SaveCredentials{Org: true, E2BKey: key}, nil); code != http.StatusOK {
			t.Fatalf("saving the org's E2B key %s: %d", key, code)
		}
	}
	if code := l.ada.call("PUT", "agent-credentials?org=lab", true, hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"}, nil); code != http.StatusOK {
		t.Fatalf("saving the org's keys: %d", code)
	}
	for _, name := range []string{"ops", "docs"} {
		if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: name}, nil); code != http.StatusCreated {
			t.Fatalf("making %s: %d", name, code)
		}
	}
	// One with a key of its own is on no saved key, and nothing here is its business.
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "own", E2BKey: "e2b-own-key"}, nil); code != http.StatusCreated {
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
// the model is named too, and otherwise starts on the provider default.
func TestAnAgentIsPutOnTheSavedKeyThatIsNamed(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	for _, in := range []hireapi.SaveCredentials{{Org: true, Key: "sk-ant-right"}, {Org: true, Key: "sk-proj-right", Model: hireapi.Model{Provider: "openai"}}} {
		if code := l.ada.call("PUT", "agent-credentials?org=lab", true, in, nil); code != http.StatusOK {
			t.Fatalf("saving %+v: %d", in, code)
		}
	}
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "own", Front: new(true), Key: "sk-ant-right", Model: hireapi.Model{Model: "claude-opus-5-5"}}, nil); code != http.StatusCreated {
		t.Fatalf("making own: %d", code)
	}
	// The OpenAI key was saved last, so with no provider named the org's agent would not be told which.
	put := func(in hireapi.Settings) consoleAgent {
		t.Helper()
		in.Name = "own"
		if code := l.ada.call("PUT", "agents/own?org=lab", true, in, nil); code != http.StatusOK {
			t.Fatalf("putting own on %+v: %d", in.Model, code)
		}
		return consoleAgents(t, l.ada)["own"]
	}
	if a := put(hireapi.Settings{KeySaved: true, Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}); a.KeyFrom != "org" || a.Model != (hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}) {
		t.Fatalf("own on the saved Anthropic key: %+v from %q, want the model it had on the org's key", a.Model, a.KeyFrom)
	}
	if a := put(hireapi.Settings{KeySaved: true, Model: hireapi.Model{Provider: "openai"}}); a.KeyFrom != "org" || a.Model.Provider != "openai" || a.Model.Model == "" || a.Model.Model == "claude-opus-5-5" {
		t.Fatalf("own on the saved OpenAI key: %+v from %q, want org key and provider default", a.Model, a.KeyFrom)
	}
}

// Seed a pre-policy personal key directly: public writes can no longer create it.
func TestLegacyKeysArePrivateAndRemoveOnly(t *testing.T) {
	ext := newAgents(t, "")
	ext.E2BKey = ""
	l := newLab(t, ext)
	if code := l.bob.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "bobs", Key: "sk-ant-right", E2BKey: "e2b-bob-key"}, nil); code != 201 {
		t.Fatal(code)
	}
	var id, since string
	if err := l.server.store.db.QueryRow(`SELECT user_id,added_at FROM org_members JOIN users ON users.id=user_id WHERE org='lab' AND users.name='Bob'`).Scan(&id, &since); err != nil {
		t.Fatal(err)
	}
	changeAgentsState(t, l, func(st map[string]any) {
		a := st["agents"].(map[string]any)["bobs"].(map[string]any)
		st["creds"] = map[string]any{id: map[string]any{"since": since, "name": "Bob", "keys": map[string]any{"anthropic": map[string]any{"sealed": a["key_sealed"], "provider": "anthropic", "model": "private-model"}}, "e2b": a["e2b_sealed"]}}
	})
	if got := credentials(t, l.bob, ""); len(*got.Mine) != 2 || len(got.Org) != 0 {
		t.Fatalf("old credentials: %+v", got)
	}
	if got := credentials(t, l.ada, ""); len(*got.Mine) != 0 || len(got.Org) != 0 {
		t.Fatalf("private credentials disclosed: %+v", got)
	}
	for _, in := range []hireapi.Settings{{Name: "other", E2BKey: "e2b-bob-key", KeySaved: true}, {Name: "other", Key: "sk-ant-right"}} {
		if code := l.bob.call("POST", "agents?org=lab", true, in, nil); code != 400 {
			t.Fatalf("used old credentials: %d", code)
		}
	}
	for _, kind := range []string{"anthropic", "e2b"} {
		path := "agent-credentials/mine/" + kind + "?org=lab"
		if code := l.ada.call("DELETE", path, true, nil, nil); code != 404 {
			t.Fatal(code)
		}
		if code := l.bob.call("DELETE", path, true, nil, nil); code != 200 {
			t.Fatal(code)
		}
	}
	if got := credentials(t, l.bob, ""); len(*got.Mine) != 0 || len(got.Org) != 0 {
		t.Fatalf("credentials left: %+v", got)
	}
}

// A hire left on a provider this server no longer takes says so when it is messaged, sends what was kept for
// it nowhere, and stays there through a change to anything else. It answers again once it is given a key.
func TestAHireOnAProviderTheServerDoesNotTakeSaysSoUntilItIsGivenAnother(t *testing.T) {
	l, _, w := subsLab(t)
	changeAgentsState(t, l, func(st map[string]any) {
		st["agents"].(map[string]any)["ops"].(map[string]any)["provider"] = "dari-link"
	})
	waitFor(t, "ops to be read as it was saved", func() bool { return consoleAgents(t, l.ada)["ops"].Model.Provider == "dari-link" })
	say(t, l, "anyone there?")
	failedWith(t, l, "which this server does not take")
	brief := "be brief"
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", Prompt: &brief}, nil); code != http.StatusOK {
		t.Fatalf("giving ops a prompt: %d", code)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Prompt != "be brief" || ops.Model.Provider != "dari-link" {
		t.Fatalf("ops after a new prompt: prompt %q on %q, want it where it was", ops.Prompt, ops.Model.Provider)
	}
	say(t, l, "and with a prompt?")
	failedWith(t, l, "which this server does not take")
	if given := w.given(); len(given) != 0 {
		t.Fatalf("the worker was given %+v for a provider the server does not take", given)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}, nil); code != http.StatusOK {
		t.Fatalf("giving ops a key: %d", code)
	}
	if now := consoleAgents(t, l.ada)["ops"].Model.Provider; now != "anthropic" {
		t.Fatalf("ops with a key is on %q, want anthropic", now)
	}
	say(t, l, "and now?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
}

// One left there with nothing kept for it, as one that was never connected, is not moved to the server's own
// model: it says the same, and a change to anything else leaves it there.
func TestAHireLeftOnAnUntakenProviderWithNoKeyDoesNotThinkWithTheServers(t *testing.T) {
	agents := newAgents(t, "")
	agents.Key, agents.Default = "sk-ant-right", hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}
	l, w := newLab(t, agents), fakeWorkerOf(t, agents)
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "ops"}, nil); code != http.StatusCreated {
		t.Fatalf("Ada making ops on the server's model: %d", code)
	}
	changeAgentsState(t, l, func(st map[string]any) {
		ops := st["agents"].(map[string]any)["ops"].(map[string]any)
		ops["provider"], ops["model"] = "dari-link", "dari/routing"
	})
	waitFor(t, "ops to be read as it was saved", func() bool { return consoleAgents(t, l.ada)["ops"].Model.Provider == "dari-link" })
	brief := "be brief"
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", Prompt: &brief}, nil); code != http.StatusOK {
		t.Fatalf("giving ops a prompt: %d", code)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Prompt != "be brief" || ops.Model.Provider != "dari-link" {
		t.Fatalf("ops after a new prompt: prompt %q on %q, want it where it was", ops.Prompt, ops.Model.Provider)
	}
	say(t, l, "anyone there?")
	failedWith(t, l, "which this server does not take")
	if given := w.given(); len(given) != 0 {
		t.Fatalf("the worker was given %+v on the server's key", given)
	}
}

// Why a hire's model failed is said of that model: given another, or a key for it, it says nothing until its next
// message. A change to anything else leaves the failure as it was, and so does naming the model it has, whose
// key is sealed again.
func TestAHireGivenAnotherModelNoLongerSaysTheOldOneFailed(t *testing.T) {
	l, _, _ := subsLab(t)
	const old = "it isn't connected with Dari: Connect With Dari on the hire's Model tab in the console"
	failWith := func(why string) {
		t.Helper()
		changeAgentsState(t, l, func(st map[string]any) {
			st["agents"].(map[string]any)["ops"].(map[string]any)["failed"] = why
		})
		waitFor(t, "ops to be read as it was saved", func() bool { return consoleAgents(t, l.ada)["ops"].Failed == why })
	}
	edit := func(what string, in hireapi.Settings) string {
		t.Helper()
		in.Name = "ops"
		if code := l.ada.call("PUT", "agents/ops?org=lab", true, in, nil); code != http.StatusOK {
			t.Fatalf("%s: %d", what, code)
		}
		return consoleAgents(t, l.ada)["ops"].Failed
	}
	failWith(old)
	brief := "be brief"
	if failed := edit("giving ops a prompt", hireapi.Settings{Prompt: &brief}); failed != old {
		t.Fatalf("ops after a new prompt says %q, want what it said", failed)
	}
	sealed := func() string {
		t.Helper()
		var st map[string]any
		if err := json.Unmarshal([]byte(agentsState(t, l)), &st); err != nil {
			t.Fatal(err)
		}
		return st["agents"].(map[string]any)["ops"].(map[string]any)["key_sealed"].(string)
	}
	had := sealed()
	if failed := edit("naming the model ops has", hireapi.Settings{Model: hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}}); failed != old || sealed() != had {
		t.Fatalf("ops named the model it has says %q, want what it said, with its key kept as it was", failed)
	}
	if failed := edit("giving ops another model", hireapi.Settings{Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}); failed != "" {
		t.Fatalf("ops on another model still says %q", failed)
	}
	failWith(old)
	if failed := edit("giving ops a key", hireapi.Settings{Key: "sk-ant-right"}); failed != "" {
		t.Fatalf("ops given a key still says %q", failed)
	}
}

// A message its model failed while the hire was given another is not said of the new one. Named the model it has
// meanwhile, it is still that one, and the failure is said.
func TestAMessageThatFailsAfterTheModelChangedSaysNothingOfTheNewOne(t *testing.T) {
	l, _, w := subsLab(t)
	w.stall, w.stalled, w.resume = true, make(chan struct{}), make(chan struct{})
	say(t, l, "stall, then break")
	<-w.stalled
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}, nil); code != http.StatusOK {
		t.Fatalf("giving ops another model: %d", code)
	}
	close(w.resume)
	waitFor(t, "the message to be finished", func() bool { return consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	if failed := consoleAgents(t, l.ada)["ops"].Failed; failed != "" {
		t.Fatalf("ops on another model says %q, which was said of the one it had", failed)
	}
	say(t, l, "break")
	failedWith(t, l, "the model refused")

	w.stall, w.stalled, w.resume, w.once = true, make(chan struct{}), make(chan struct{}), sync.Once{}
	say(t, l, "stall, then break")
	<-w.stalled
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}, nil); code != http.StatusOK {
		t.Fatalf("naming the model ops has: %d", code)
	}
	changeAgentsState(t, l, func(st map[string]any) {
		st["agents"].(map[string]any)["ops"].(map[string]any)["failed"] = ""
	})
	close(w.resume)
	failedWith(t, l, "the model refused")
}

func TestOrganizationKeyRotationKeepsEachHiresModel(t *testing.T) {
	t.Setenv("CONTEXT_DROP_CREDENTIAL_ENDPOINT_HOSTS", "models.example.test")
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	const endpoint = "https://models.example.test/v1"
	save := func(key, base string, want int) {
		t.Helper()
		var out hireapi.Credentials
		// An older client still sending a model must not bind or publish it.
		in := hireapi.SaveCredentials{Org: true, Key: key, Model: hireapi.Model{Provider: "custom", BaseURL: base, Model: "legacy-default"}}
		if got := l.ada.call("PUT", "agent-credentials?org=lab", true, in, &out); got != want {
			t.Fatalf("save: %d", got)
		}
		if want == 200 && (len(out.Org) != 1 || out.Org[0].Model != "" || out.Org[0].BaseURL != endpoint || strings.Contains(agentsState(t, l), "legacy-default")) {
			t.Fatal("stored a model or lost endpoint")
		}
	}
	save("first", endpoint, 200)
	names := []string{"writer", "editor"}
	for _, name := range names {
		in := hireapi.Settings{Name: name, KeySaved: true, Model: hireapi.Model{Provider: "custom", Model: name + "-model", BaseURL: "https://other.example.test"}}
		if got := l.ada.call("POST", "agents?org=lab", true, in, nil); got != 400 {
			t.Fatalf("redirected key: %d", got)
		}
		in.BaseURL = ""
		if got := l.ada.call("POST", "agents?org=lab", true, in, nil); got != 201 {
			t.Fatalf("create %s: %d", name, got)
		}
	}
	n := 0
	check := func(key string) {
		for _, name := range names {
			if code := l.ada.call("POST", "agents/"+name+"/messages?org=lab", true, map[string]string{"text": "hello"}, nil); code != 202 {
				t.Fatal(code)
			}
			waitFor(t, "worker", func() bool { return len(w.given()) > n })
			turn := w.given()[n]
			n++
			if turn.Model.Model != name+"-model" || turn.Model.BaseURL != endpoint || turn.Key != key {
				t.Fatalf("%s wrong key or model: %+v", name, turn.Model)
			}
		}
	}
	check("first")
	save("wrong", endpoint, 502)
	save("replacement", endpoint+"/other", 400)
	check("first")
	save("replacement", endpoint, 200)
	check("replacement")
}

func TestNamedKeysSelectAndRotateOnlyTheirOwnSlot(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	const creds = "agent-credentials"
	const org = "?org=lab"
	const primary = "sk-ant-synthetic-primary"
	const secondary = "sk-ant-synthetic-secondary"
	const replacement = "sk-ant-synthetic-rotation"
	add := func(b *browser, label, key string, status int) hireapi.Credentials {
		t.Helper()
		var out hireapi.Credentials
		body := map[string]any{"org": true, "add": true, "label": label, "provider": "anthropic", "key": key}
		if code := b.call("PUT", creds+org, true, body, &out); code != status {
			t.Fatalf("adding %s: %d (want %d)", label, code, status)
		}
		return out
	}
	add(l.bob, "Not allowed", primary, http.StatusForbidden)
	first := item(add(l.ada, "Primary", primary, http.StatusOK).Org, "anthropic")
	if first.ID == first.Kind || first.ID == "" {
		t.Fatalf("a console add used the CLI default slot: %+v", first)
	}
	list := add(l.ada, "Secondary", secondary, http.StatusOK).Org
	n := slices.IndexFunc(list, func(i hireapi.SavedItem) bool { return i.ID != first.ID && i.Kind == first.Kind })
	if n < 0 {
		t.Fatalf("a second named key overwrote its provider's slot: %+v", list)
	}
	other := list[n]
	read := credentials(t, l.bob, "")
	if read.CanOrg || len(read.Org) != 2 || other.Label != "Secondary" || other.LastFour != "dary" || len(other.Fingerprint) != 16 {
		t.Fatalf("unexpected inventory: %+v", read)
	}
	path := creds + "/org/" + other.ID
	rename := map[string]any{"label": "Operations", "at": other.At}
	if code := l.bob.call("PATCH", path+org, true, rename, nil); code != http.StatusForbidden {
		t.Fatalf("member rename: %d", code)
	}
	if code := l.ada.call("PATCH", path+org, false, rename, nil); code != http.StatusForbidden {
		t.Fatalf("rename without CSRF header: %d", code)
	}
	if code := l.ada.call("PATCH", path+org, true, rename, nil); code != http.StatusOK {
		t.Fatalf("owner rename: %d", code)
	}
	in := hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5", Credential: other.ID}}
	if code := l.bob.call("POST", "agents"+org, true, in, nil); code != http.StatusBadRequest {
		t.Fatalf("member used org key: %d", code)
	}
	if code := l.ada.call("POST", "agents"+org, true, in, nil); code != http.StatusCreated {
		t.Fatalf("making a hire on the second key: %d", code)
	}
	say(t, l, "first use of selected credential")
	waitFor(t, "operation to reach worker", func() bool { return len(w.given()) == 1 })
	if w.given()[0].Key != secondary {
		t.Fatal("hire did not use the selected slot")
	}
	rotate := map[string]any{"org": true, "id": other.ID, "at": other.At, "provider": "anthropic", "key": replacement}
	if code := l.ada.call("PUT", creds+org, true, rotate, nil); code != http.StatusOK {
		t.Fatalf("rotation: %d", code)
	}
	if code := l.ada.call("PUT", creds+org, true, rotate, nil); code != http.StatusConflict {
		t.Fatalf("stale rotation: %d", code)
	}
	if code := l.ada.call("DELETE", path+org+"&at="+other.At.Format(time.RFC3339Nano), true, nil, nil); code != http.StatusConflict {
		t.Fatalf("stale deletion: %d", code)
	}
	say(t, l, "next use after rotation")
	waitFor(t, "rotation to reach worker", func() bool { return len(w.given()) == 2 })
	if w.given()[1].Key != replacement || w.given()[1].Model.Model != in.Model.Model {
		t.Fatal("rotation did not preserve model and slot")
	}
	rows := credentials(t, l.ada, "").Org
	n = slices.IndexFunc(rows, func(i hireapi.SavedItem) bool { return i.ID == other.ID })
	if n < 0 || rows[n].Label != "Operations" || !slices.Equal(rows[n].UsedBy, []string{"ops"}) || item(rows, first.Kind).ID == "" || len(rows) != 2 {
		t.Fatalf("unexpected rotated inventory: %+v", rows)
	}
	raw, _ := json.Marshal(rows)
	for _, secret := range []string{primary, secondary, replacement} {
		if strings.Contains(string(raw), secret) || strings.Contains(agentsState(t, l), secret) {
			t.Fatal("plaintext secret in inventory or storage")
		}
	}
	if code := l.ada.call("DELETE", path+org+"&at="+rows[n].At.Format(time.RFC3339Nano), true, nil, nil); code != http.StatusOK {
		t.Fatalf("removal: %d", code)
	}
	add(l.ada, "Operations", primary, http.StatusOK)
	say(t, l, "do not fall back")
	failedWith(t, l, "key, which is gone")
	if len(w.given()) != 2 {
		t.Fatal("a different key paid after removal")
	}
}

func TestConsoleCustomCredentialPinsAllowlistedDestination(t *testing.T) {
	t.Setenv("CONTEXT_DROP_CREDENTIAL_ENDPOINT_HOSTS", "router.example.invalid:8443")
	l := newLab(t, newAgents(t, ""))
	const path = "agent-credentials?org=lab"
	body := map[string]any{"org": true, "add": true, "label": "Routing", "provider": "custom", "model_ids": []string{"writer-v2"}, "key": "synthetic-router-key"}
	for _, endpoint := range []string{"http://router.example.invalid:8443/v1", "https://router.example.invalid/v1", "https://router.example.invalid:8443/v1?token=no", "https://other.example.invalid/v1"} {
		body["base_url"] = endpoint
		if code := l.ada.call("PUT", path, true, body, nil); code != http.StatusBadRequest {
			t.Fatalf("endpoint %s: %d", endpoint, code)
		}
	}
	if code := l.ada.call("PUT", path, true, hireapi.SaveCredentials{Org: true, Key: "synthetic-router-key", Model: hireapi.Model{Provider: "custom", BaseURL: "https://other.example.invalid/v1"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("legacy console save to a disallowed endpoint: %d", code)
	}
	body["base_url"] = "https://router.example.invalid:8443/v1"
	var out hireapi.Credentials
	if code := l.ada.call("PUT", path, true, body, &out); code != http.StatusOK {
		t.Fatalf("allowed endpoint: %d", code)
	}
	saved := item(out.Org, "custom")
	if !out.CustomEndpoints || !slices.Equal(saved.ModelIDs, []string{"writer-v2"}) {
		t.Fatalf("endpoint details not saved: %+v", saved)
	}
	body = map[string]any{"org": true, "id": saved.ID, "at": saved.At, "provider": "custom", "key": "synthetic-new-router-key", "base_url": "https://router.example.invalid:8443/other"}
	if code := l.ada.call("PUT", path, true, body, nil); code != http.StatusBadRequest {
		t.Fatalf("a replacement changed the endpoint: %d", code)
	}
}
