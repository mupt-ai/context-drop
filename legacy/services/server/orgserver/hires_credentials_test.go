package orgserver

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

type callCase struct {
	b            *browser
	method, path string
	in           any
	want         int
}

func labCall(t *testing.T, b *browser, method, path string, in, out any, want int) {
	t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	got := b.call(method, path+sep+"org=lab", true, in, out)
	requiretest.That(t, got == want, "%s %s: got %d, want %d", method, path, got, want)
}

func runCalls(t *testing.T, cases ...callCase) {
	t.Helper()
	for _, tc := range cases {
		labCall(t, tc.b, tc.method, tc.path, tc.in, nil, tc.want)
	}
}

func hireOf(t *testing.T, b *browser, name string) consoleAgent {
	t.Helper()
	return consoleAgents(t, b)[name]
}

func credentials(t *testing.T, b *browser) hireapi.Credentials {
	t.Helper()
	var out hireapi.Credentials
	labCall(t, b, "GET", "agent-credentials", nil, &out, http.StatusOK)
	return out
}

func item(items []hireapi.SavedItem, kind string) hireapi.SavedItem {
	for _, i := range items {
		if i.Kind == kind {
			return i
		}
	}
	return hireapi.SavedItem{}
}

func agentsState(t *testing.T, l lab) string {
	t.Helper()
	var saved string
	requiretest.NoError(t, l.server.store.db.QueryRow(`SELECT data FROM extension_state WHERE name = 'agents' AND org = 'lab'`).Scan(&saved))
	return saved
}

func assertNotStored(t *testing.T, l lab, secrets ...string) {
	t.Helper()
	raw := agentsState(t, l)
	for _, s := range secrets {
		requiretest.That(t, !strings.Contains(raw, s), "secret %q stored in plaintext", s)
	}
}

// changeAgentsState updates persisted hires state with CAS so concurrent worker writes aren't clobbered.
func changeAgentsState(t *testing.T, l lab, change func(st map[string]any)) {
	t.Helper()
	for range 50 {
		was := agentsState(t, l)
		var st map[string]any
		requiretest.NoError(t, json.Unmarshal([]byte(was), &st))
		change(st)
		data, err := json.Marshal(st)
		requiretest.NoError(t, err)
		res, err := l.server.store.db.Exec(`UPDATE extension_state SET data = ? WHERE name = 'agents' AND org = 'lab' AND data = ?`, string(data), was)
		requiretest.NoError(t, err)
		if n, _ := res.RowsAffected(); n == 1 {
			return
		}
	}
	t.Fatal("hires state kept changing during update")
}

func setAgentState(t *testing.T, l lab, name string, fn func(map[string]any)) {
	t.Helper()
	changeAgentsState(t, l, func(st map[string]any) { fn(st["agents"].(map[string]any)[name].(map[string]any)) })
}

// workerKilled is the org computers w was told to throw away.
func workerKilled(w *fakeWorker) []string {
	w.Mu.Lock()
	defer w.Mu.Unlock()
	return slices.DeleteFunc(slices.Clone(w.Killed), func(k string) bool { return !strings.Contains(k, "/scope/org in ") })
}

func wantWorkerTurn(t *testing.T, w *fakeWorker, idx int) workerTurn {
	t.Helper()
	waitFor(t, "worker turn", func() bool { return len(w.Given()) > idx })
	return w.Given()[idx]
}

func stallWorker(t *testing.T, w *fakeWorker) func() {
	t.Helper()
	w.Stall, w.Stalled, w.Resume, w.Once = true, make(chan struct{}), make(chan struct{}), sync.Once{}
	resume := sync.OnceFunc(func() { close(w.Resume) })
	t.Cleanup(resume)
	return resume
}

func TestLegacyServerComputerRequestDoesNotSelectSavedKey(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	runCalls(t,
		callCase{l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"}, 200},
		callCase{l.ada, "POST", "agents", map[string]any{"name": "ops", "e2b_server": true}, 400},
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "ops"}, 201},
	)
	say(t, l, "run: echo one")
	c := wantWorkerTurn(t, w, 0).Computer
	requiretest.That(t, c != nil && c.Key == "e2b-org-key", "worker did not get the saved computer key")
}

func TestLegacyComputerNeedsExplicitMigration(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	runCalls(t,
		callCase{l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"}, 200},
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "ops"}, 201},
	)
	// A hosted computer was stored with sandbox=true and neither key field.
	changeAgentsState(t, l, func(st map[string]any) {
		c := st["agents"].(map[string]any)["ops"].(map[string]any)
		delete(c, "e2b_from")
	})
	say(t, l, "run: echo before")
	c := wantWorkerTurn(t, w, 0).Computer
	requiretest.That(t, c != nil && c.Key == "" && strings.Contains(c.Error, "--e2b-key"), "missing key should leave computer unavailable")
	labCall(t, l.ada, "PUT", "agents/ops", hireapi.Settings{E2BSaved: true}, nil, 200)
	say(t, l, "run: echo after")
	c = wantWorkerTurn(t, w, 1).Computer
	requiretest.That(t, c != nil && c.Key == "e2b-org-key" && c.Error == "", "explicit key selection should restore computer access")
}

func TestSavedKeysLifecycle(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)

	runCalls(t,
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "ops"}, 400},
		callCase{l.bob, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right"}, 403},
		callCase{l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-wrong"}, 502},
		callCase{l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, E2BKey: "e2b-wrong"}, 400},
		callCase{l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Key: "sk-ant-right"}, 400},
		callCase{l.bob, "PUT", "agent-credentials", hireapi.SaveCredentials{E2BKey: "e2b-bob-key"}, 400},
	)

	var saved hireapi.Credentials
	labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"}, &saved, 200)
	requiretest.That(t, len(saved.Org) == 2 && saved.Org[0].Kind == "anthropic" && saved.Org[1].Kind == "e2b" && saved.Org[0].Model == "" && saved.CanOrg, "saved org creds: %+v", saved)
	assertNotStored(t, l, "sk-ant-right", "e2b-org-key")

	var ops consoleAgent
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{Name: "ops"}, &ops, 201)
	requiretest.That(t, ops.Model == (hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}) && ops.OwnKey && ops.KeyFrom == "org" && ops.Sandbox && ops.OwnE2B && ops.E2BFrom == "org", "ops: %+v", ops.Status)
	assertNotStored(t, l, `"key_sealed"`, `"e2b_sealed"`)
	say(t, l, "run: echo one")
	requiretest.That(t, wantWorkerTurn(t, w, 0).Key == "sk-ant-right", "worker did not get org key")

	// Model switches within saved provider work; unsaved provider fails; explicit provider selects its saved key and model/default.
	runCalls(t,
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", Model: hireapi.Model{Model: "claude-opus-5-5"}}, 200},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "openai"}}, 400},
		callCase{l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-proj-right", Model: hireapi.Model{Provider: "openai"}}, 200},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", KeySaved: true, Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}, 200},
	)
	a := hireOf(t, l.ada, "ops")
	requiretest.That(t, a.Model == (hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}) && a.KeyFrom == "org", "explicit anthropic: %+v from %q", a.Model, a.KeyFrom)
	labCall(t, l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", KeySaved: true, Model: hireapi.Model{Provider: "openai"}}, nil, 200)
	a = hireOf(t, l.ada, "ops")
	requiretest.That(t, a.KeyFrom == "org" && a.Model.Provider == "openai" && a.Model.Model != "" && a.Model.Model != "claude-opus-5-5", "explicit openai: %+v from %q", a.Model, a.KeyFrom)
	labCall(t, l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", KeySaved: true, Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}, nil, 200)

	// A hire given keys of its own is on none of the org's.
	var own consoleAgent
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{Name: "own", Key: "sk-ant-right", E2BKey: "e2b-bob-key"}, &own, 201)
	requiretest.That(t, own.E2BFrom == "" && own.KeyFrom == "" && slices.Equal(item(credentials(t, l.ada).Org, "anthropic").UsedBy, []string{"ops"}), "own keys or UsedBy mismatch: %+v", own.Status)

	// Removing the org key blocks hires using it; re-saving resumes them.
	runCalls(t,
		callCase{l.bob, "DELETE", "agent-credentials/org/anthropic", nil, 403},
		callCase{l.ada, "DELETE", "agent-credentials/org/anthropic", nil, 200},
		callCase{l.ada, "DELETE", "agent-credentials/org/anthropic", nil, 404},
	)
	say(t, l, "and tomorrow?")
	failedWith(t, l, "saved anthropic key, which is gone")
	requiretest.That(t, !hireOf(t, l.ada, "ops").OwnKey, "ops kept OwnKey after removal")
	labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right"}, nil, 200)
	say(t, l, "and the day after?")
	wantWorkerTurn(t, w, 1)
}

func TestSavedKeysAndProvidersFailClosed(t *testing.T) {
	ext := newAgents(t, "")
	ext.Key, ext.Default = "sk-ant-right", hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)

	// Unreadable saved org key fails closed (500) instead of falling back to the server's key.
	labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right"}, nil, 200)
	changeAgentsState(t, l, func(st map[string]any) {
		for _, cr := range st["creds"].(map[string]any) {
			for _, k := range cr.(map[string]any)["keys"].(map[string]any) {
				k.(map[string]any)["sealed"] = "not-sealed-by-this-server"
			}
		}
	})
	runCalls(t,
		callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "scout"}, 500},
		callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "scout", KeySaved: true}, 500},
		callCase{l.ada, "DELETE", "agent-credentials/org/anthropic", nil, 200},
		callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right"}, 201},
		callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "srv"}, 201},
	)
	_, made := consoleAgents(t, l.ada)["scout"]
	requiretest.That(t, !made, "scout created despite unreadable org key")

	// Hires left on an untaken provider (with own key or server default) stay blocked through edits until reconfigured.
	setAgentState(t, l, "ops", func(a map[string]any) { a["provider"] = "dari-link" })
	setAgentState(t, l, "srv", func(a map[string]any) { a["provider"], a["model"] = "dari-link", "dari/routing" })
	brief := "be brief"
	for _, name := range []string{"ops", "srv"} {
		waitFor(t, name+" loaded", func() bool { return hireOf(t, l.ada, name).Model.Provider == "dari-link" })
		labCall(t, l.ada, "PUT", "agents/"+name, hireapi.Settings{Name: name, Prompt: &brief}, nil, 200)
		a := hireOf(t, l.ada, name)
		requiretest.That(t, a.Prompt == brief && a.Model.Provider == "dari-link", "%s after prompt: %+v", name, a.Status)
		labCall(t, l.ada, "POST", "agents/"+name+"/messages", map[string]string{"text": "anyone there?"}, nil, 202)
		waitFor(t, name+" untaken", func() bool { return strings.Contains(hireOf(t, l.ada, name).Failed, "which this server does not take") })
	}
	requiretest.That(t, len(w.Given()) == 0, "worker called for untaken providers: %+v", w.Given())

	labCall(t, l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", Key: "sk-ant-right"}, nil, 200)
	requiretest.That(t, hireOf(t, l.ada, "ops").Model.Provider == "anthropic", "ops did not move to anthropic")
	say(t, l, "and now?")
	wantWorkerTurn(t, w, 0)
}

func TestSavedE2BAccountTransitionsAndSandboxCleanup(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	saveE2B := func(key string) {
		labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, E2BKey: key}, nil, 200)
	}

	runCalls(t,
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "ops", Front: new(true), Key: "sk-ant-right", E2BKey: "e2b-org-key"}, 201},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", KeySaved: true}, 400},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", E2BSaved: true}, 400},
		callCase{l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", E2BKey: "e2b-org-key"}, 200},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", KeySaved: true, E2BSaved: true}, 200},
	)
	a := hireOf(t, l.ada, "ops")
	requiretest.That(t, a.KeyFrom == "org" && a.E2BFrom == "org" && a.Model.Provider == "anthropic" && len(workerKilled(w)) == 0, "same-account saved E2B: %+v killed=%v", a.Status, workerKilled(w))

	labCall(t, l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", E2BKey: "e2b-other-key"}, nil, 200)
	a = hireOf(t, l.ada, "ops")
	requiretest.That(t, a.E2BFrom == "" && a.OwnE2B && len(workerKilled(w)) == 1, "other-account inline E2B: from=%q killed=%v", a.E2BFrom, workerKilled(w))

	// Same-account org E2B rotation keeps sandboxes; account change & delete kill only org-E2B hires.
	runCalls(t,
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", E2BSaved: true}, 200},
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "docs"}, 201},
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "own", E2BKey: "e2b-own-key"}, 201},
	)
	base := len(workerKilled(w))
	saveE2B("e2b-org-key")
	saveE2B("e2b-org-key-rotated")
	requiretest.That(t, len(workerKilled(w)[base:]) == 0, "same-account rotation killed %v", workerKilled(w)[base:])

	saveE2B("e2b-other-key")
	got := workerKilled(w)[base:]
	requiretest.That(t, len(got) == 2 && strings.HasSuffix(got[0], " in e2b-org-key-rotated") && strings.HasSuffix(got[1], " in e2b-org-key-rotated") && got[0] != got[1], "account change killed %v", got)

	labCall(t, l.ada, "DELETE", "agent-credentials/org/e2b", nil, nil, 200)
	got = workerKilled(w)[base:]
	requiretest.That(t, len(got) == 4 && strings.HasSuffix(got[2], " in e2b-other-key") && strings.HasSuffix(got[3], " in e2b-other-key") && hireOf(t, l.ada, "ops").E2BFrom == "org", "key deletion: %v", got)
}

func TestMachineKeySavesRequireOrgApproval(t *testing.T) {
	ext := newAgents(t, "")
	l := newLab(t, ext)
	ctx := t.Context()
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, agentapi.AcceptOrg)
	requiretest.That(t, code(desk.Post(ctx, "agents/credentials/set", hireapi.SaveCredentials{Key: "sk-ant-right", E2BKey: "e2b-bob-key"}, nil)) == "bad_request", "private key save allowed")
	requiretest.That(t, code(desk.Post(ctx, "agents/credentials/connect", map[string]any{"kind": subChatGPT, "org": true}, nil)) == "bad_request", "org sub connect allowed")
	ask, done := asking(t, desk.Client, func(c agentapi.Client) error {
		return c.Post(ctx, "agents/credentials/set", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right"}, nil)
	})
	requiretest.That(t, decide(l.ada, ask, true) == http.StatusNoContent, "approve org key failed")
	requiretest.NoError(t, finished(t, "saving org key", done))
	var out hireapi.Credentials
	must(t, desk.Client, "agents/credentials/list", struct{}{}, &out)
	requiretest.That(t, len(out.Org) == 1 && out.Org[0].Kind == "anthropic", "credentials/list: %+v", out)
	requiretest.That(t, code(desk.Post(ctx, "agents/credentials/remove", hireapi.RemoveCredentials{Kind: "anthropic"}, nil)) == "not_found", "private remove touched org key")
}

func TestLegacyKeysArePrivateAndRemoveOnly(t *testing.T) {
	ext := newAgents(t, "")
	l := newLab(t, ext)
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{Name: "bobs", Key: "sk-ant-right", E2BKey: "e2b-bob-key"}, nil, 201)
	var id, since string
	requiretest.NoError(t, l.server.store.db.QueryRow(`SELECT user_id,added_at FROM org_members JOIN users ON users.id=user_id WHERE org='lab' AND users.name='Bob'`).Scan(&id, &since))
	changeAgentsState(t, l, func(st map[string]any) {
		a := st["agents"].(map[string]any)["bobs"].(map[string]any)
		st["creds"] = map[string]any{id: map[string]any{
			"since": since, "name": "Bob", "e2b": a["e2b_sealed"],
			"keys": map[string]any{"anthropic": map[string]any{"sealed": a["key_sealed"], "provider": "anthropic", "model": "private-model"}},
		}}
	})
	bobCreds, adaCreds := credentials(t, l.bob), credentials(t, l.ada)
	requiretest.That(t, len(*bobCreds.Mine) == 2 && len(bobCreds.Org) == 0 && len(*adaCreds.Mine) == 0 && len(adaCreds.Org) == 0, "legacy visibility: bob=%+v ada=%+v", bobCreds, adaCreds)
	runCalls(t,
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "other", E2BKey: "e2b-bob-key", KeySaved: true}, 400},
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "other", Key: "sk-ant-right"}, 400},
		callCase{l.ada, "DELETE", "agent-credentials/mine/anthropic", nil, 404},
		callCase{l.bob, "DELETE", "agent-credentials/mine/anthropic", nil, 200},
		callCase{l.ada, "DELETE", "agent-credentials/mine/e2b", nil, 404},
		callCase{l.bob, "DELETE", "agent-credentials/mine/e2b", nil, 200},
	)
	bobCreds = credentials(t, l.bob)
	requiretest.That(t, len(*bobCreds.Mine) == 0 && len(bobCreds.Org) == 0, "credentials remained: %+v", bobCreds)
}

func TestFailureMessageTracksModelChanges(t *testing.T) {
	l, _, w := subsLab(t)
	const old = "it isn't connected with Dari: Connect With Dari on the hire's Model tab in the console"
	setFailed := func(why string) {
		setAgentState(t, l, "ops", func(a map[string]any) { a["failed"] = why })
		waitFor(t, "failed synced", func() bool { return hireOf(t, l.ada, "ops").Failed == why })
	}
	editOps := func(in hireapi.Settings) string {
		in.Name = "ops"
		labCall(t, l.ada, "PUT", "agents/ops", in, nil, 200)
		return hireOf(t, l.ada, "ops").Failed
	}
	sealed := func() string {
		var st map[string]any
		requiretest.NoError(t, json.Unmarshal([]byte(agentsState(t, l)), &st))
		return st["agents"].(map[string]any)["ops"].(map[string]any)["key_sealed"].(string)
	}

	setFailed(old)
	brief, had := "be brief", sealed()
	requiretest.That(t, editOps(hireapi.Settings{Prompt: &brief}) == old, "prompt edit cleared failure")
	requiretest.That(t, editOps(hireapi.Settings{Model: hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}}) == old && sealed() == had, "no-op model edit changed failure or key")
	requiretest.That(t, editOps(hireapi.Settings{Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}) == "", "model change kept failure")
	setFailed(old)
	requiretest.That(t, editOps(hireapi.Settings{Key: "sk-ant-right"}) == "", "key change kept failure")

	// In-flight failure is dropped after a model change (opus -> sonnet), then recorded on a no-op edit (sonnet -> sonnet).
	for _, changed := range []bool{true, false} {
		resume := stallWorker(t, w)
		say(t, l, "stall, then break")
		<-w.Stalled
		editOps(hireapi.Settings{Model: hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}})
		if !changed {
			setAgentState(t, l, "ops", func(a map[string]any) { a["failed"] = "" })
		}
		resume()
		if changed {
			waitFor(t, "stalled turn done", func() bool { return hireOf(t, l.ada, "ops").Waiting == 0 })
			requiretest.That(t, hireOf(t, l.ada, "ops").Failed == "", "stale turn failed new model")
			say(t, l, "break")
		}
		failedWith(t, l, "the model refused")
	}
}

func TestCustomCredentialAllowlistAndRotation(t *testing.T) {
	t.Setenv("CONTEXT_DROP_CREDENTIAL_ENDPOINT_HOSTS", "models.example.test,router.example.invalid:8443")
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)

	named := map[string]any{"org": true, "add": true, "label": "Routing", "provider": "custom", "model_ids": []string{"writer-v2"}, "key": "synthetic-router-key"}
	for _, bad := range []string{"http://router.example.invalid:8443/v1", "https://router.example.invalid/v1", "https://router.example.invalid:8443/v1?token=no", "https://other.example.invalid/v1"} {
		named["base_url"] = bad
		labCall(t, l.ada, "PUT", "agent-credentials", named, nil, 400)
	}
	labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "synthetic-router-key", Model: hireapi.Model{Provider: "custom", BaseURL: "https://other.example.invalid/v1"}}, nil, 400)

	named["base_url"] = "https://router.example.invalid:8443/v1"
	var out hireapi.Credentials
	labCall(t, l.ada, "PUT", "agent-credentials", named, &out, 200)
	saved := item(out.Org, "custom")
	requiretest.That(t, out.CustomEndpoints && slices.Equal(saved.ModelIDs, []string{"writer-v2"}), "custom endpoint details: %+v", saved)
	labCall(t, l.ada, "PUT", "agent-credentials", map[string]any{"org": true, "id": saved.ID, "at": saved.At, "provider": "custom", "key": "synthetic-new-router-key", "base_url": "https://router.example.invalid:8443/other"}, nil, 400)

	const endpoint = "https://models.example.test/v1"
	saveDefault := func(key, base string, want int) {
		var res hireapi.Credentials
		labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: key, Model: hireapi.Model{Provider: "custom", BaseURL: base, Model: "legacy-default"}}, &res, want)
		if want == 200 {
			i := slices.IndexFunc(res.Org, func(c hireapi.SavedItem) bool { return c.ID == "custom" })
			requiretest.That(t, i >= 0 && res.Org[i].Model == "" && res.Org[i].BaseURL == endpoint, "default custom slot: %+v", res.Org)
			assertNotStored(t, l, "legacy-default")
		}
	}
	saveDefault("first", endpoint, 200)
	names := []string{"writer", "editor"}
	for _, name := range names {
		runCalls(t,
			callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: name, KeySaved: true, Model: hireapi.Model{Provider: "custom", Model: name + "-model", BaseURL: "https://other.example.test"}}, 400},
			callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: name, KeySaved: true, Model: hireapi.Model{Provider: "custom", Model: name + "-model"}}, 201},
		)
	}
	turnIdx := 0
	checkTurns := func(key string) {
		for _, name := range names {
			labCall(t, l.ada, "POST", "agents/"+name+"/messages", map[string]string{"text": "hello"}, nil, 202)
			turn := wantWorkerTurn(t, w, turnIdx)
			turnIdx++
			requiretest.That(t, turn.Model.Model == name+"-model" && turn.Model.BaseURL == endpoint && turn.Key == key, "%s turn: %q %+v", name, turn.Key, turn.Model)
			// A key that changes while a message is still being finished has it worked on again.
			waitFor(t, name+" done", func() bool { return hireOf(t, l.ada, name).Waiting == 0 })
		}
	}
	checkTurns("first")
	saveDefault("wrong", endpoint, 502)
	saveDefault("replacement", endpoint+"/other", 400)
	checkTurns("first")
	saveDefault("replacement", endpoint, 200)
	checkTurns("replacement")
}

// The worker records its answer before the hire finishes the turn.
func waitForHireIdle(t *testing.T, b *browser, name string) {
	t.Helper()
	waitFor(t, name+" done", func() bool { return hireOf(t, b, name).Waiting == 0 })
}

func TestNamedKeysSelectAndRotateOnlyTheirOwnSlot(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	const primary, secondary, replacement = "sk-ant-synthetic-primary", "sk-ant-synthetic-secondary", "sk-ant-synthetic-rotation"
	add := func(b *browser, label, key string, want int) hireapi.Credentials {
		var out hireapi.Credentials
		labCall(t, b, "PUT", "agent-credentials", map[string]any{"org": true, "add": true, "label": label, "provider": "anthropic", "key": key}, &out, want)
		return out
	}

	add(l.bob, "Not allowed", primary, 403)
	first := item(add(l.ada, "Primary", primary, 200).Org, "anthropic")
	requiretest.That(t, first.ID != first.Kind && first.ID != "", "console add used default slot: %+v", first)
	list := add(l.ada, "Secondary", secondary, 200).Org
	other := list[slices.IndexFunc(list, func(i hireapi.SavedItem) bool { return i.ID != first.ID && i.Kind == first.Kind })]
	read := credentials(t, l.bob)
	requiretest.That(t, !read.CanOrg && len(read.Org) == 2 && other.Label == "Secondary" && other.LastFour == "dary" && len(other.Fingerprint) == 16, "inventory: %+v", read)

	path := "agent-credentials/org/" + other.ID
	rename := map[string]any{"label": "Operations", "at": other.At}
	requiretest.That(t, l.ada.call("PATCH", path+"?org=lab", false, rename, nil) == 403, "PATCH without CSRF allowed")
	in := hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Model: hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5", Credential: other.ID}}
	runCalls(t,
		callCase{l.bob, "PATCH", path, rename, 403},
		callCase{l.ada, "PATCH", path, rename, 200},
		callCase{l.bob, "POST", "agents", in, 403},
		callCase{l.ada, "POST", "agents", in, 201},
	)
	say(t, l, "first use")
	requiretest.That(t, wantWorkerTurn(t, w, 0).Key == secondary, "hire did not use selected slot")
	waitForHireIdle(t, l.ada, "ops")

	rotate := map[string]any{"org": true, "id": other.ID, "at": other.At, "provider": "anthropic", "key": replacement}
	runCalls(t,
		callCase{l.ada, "PUT", "agent-credentials", rotate, 200},
		callCase{l.ada, "PUT", "agent-credentials", rotate, 409},
		callCase{l.ada, "DELETE", path + "?at=" + other.At.Format(time.RFC3339Nano), nil, 409},
	)
	say(t, l, "after rotation")
	turn := wantWorkerTurn(t, w, 1)
	requiretest.That(t, turn.Key == replacement && turn.Model.Model == in.Model.Model, "rotation lost model or slot")
	waitForHireIdle(t, l.ada, "ops")

	rows := credentials(t, l.ada).Org
	n := slices.IndexFunc(rows, func(i hireapi.SavedItem) bool { return i.ID == other.ID })
	requiretest.That(t, n >= 0 && rows[n].Label == "Operations" && slices.Equal(rows[n].UsedBy, []string{"ops"}) && item(rows, first.Kind).ID != "" && len(rows) == 2, "rotated inventory: %+v", rows)
	raw, _ := json.Marshal(rows)
	assertNotStored(t, l, primary, secondary, replacement)
	for _, secret := range []string{primary, secondary, replacement} {
		requiretest.That(t, !strings.Contains(string(raw), secret), "plaintext secret in inventory")
	}

	labCall(t, l.ada, "DELETE", path+"?at="+rows[n].At.Format(time.RFC3339Nano), nil, nil, 200)
	add(l.ada, "Operations", primary, 200)
	say(t, l, "do not fall back")
	failedWith(t, l, "key, which is gone")
	requiretest.That(t, len(w.Given()) == 2, "different key paid after removal")
}
