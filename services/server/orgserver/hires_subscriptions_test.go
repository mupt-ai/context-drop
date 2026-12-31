package orgserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
	"contextdrop.dev/context-drop/shared/requiretest"
)

// fakeSubs simulates the worker subscription provider endpoints (device code, refresh, usage).
type fakeSubs struct {
	mu                 sync.Mutex
	approved, declined bool
	state, live        string
	n, down            int
	lasts              time.Duration
	asked              map[string]int
	serves             []string
	unlisted           bool
}

const (
	subChatGPT = "openai_codex"
	subAstra   = "openai/gpt-6.3-astra"
	subSol     = "openai/gpt-6.2-sol"
	subPath    = "agent-credentials/subscriptions/" + subChatGPT
)

func newFakeSubs() *fakeSubs { return &fakeSubs{lasts: 10 * 24 * time.Hour, asked: map[string]int{}} }

func (s *fakeSubs) set(fn func(*fakeSubs)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func (s *fakeSubs) approve() { s.set(func(s *fakeSubs) { s.approved = true }) }

func (s *fakeSubs) count(what string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[what]
}

func (s *fakeSubs) give(provider string) map[string]any {
	s.n++
	s.live = fmt.Sprintf("rt-%d", s.n)
	return map[string]any{
		"provider": provider, "accessToken": fmt.Sprintf("at-%d", s.n), "refreshToken": s.live,
		"expiresAt": time.Now().Add(s.lasts).UTC().Format(time.RFC3339), "accountId": "acct-1", "accountEmail": "ada@example.com",
	}
}

func (s *fakeSubs) serve(what, provider, state string, given json.RawMessage) (int, any) {
	refused := func(code int, why string) (int, any) { return code, map[string]any{"error": why, "code": why} }
	if s == nil {
		if what == "providers" {
			return 200, map[string]any{"providers": []any{}}
		}
		return http.StatusNotImplemented, map[string]any{"error": "this worker was built without subscriptions", "code": "unavailable"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked[what]++
	var had struct{ Provider, AccessToken, RefreshToken string }
	_ = json.Unmarshal(given, &had)
	models := []string{subAstra, subSol}
	if s.serves != nil {
		models = s.serves
	}
	switch what {
	case "providers":
		return 200, map[string]any{"providers": []map[string]any{
			{"id": subChatGPT, "name": "ChatGPT", "authorization": "device_code", "usage": true},
			{"id": "anthropic_claude_code", "name": "Claude Code", "authorization": "authorization_code"},
			{"id": "xai_grok", "name": "Grok", "authorization": "device_code"},
			{"id": "vercel_token_pass", "name": "Vercel Token Pass", "authorization": "api_key"},
		}}
	case "authorize":
		s.approved, s.declined, s.state = false, false, "state-"+provider+"-first"
		return 200, map[string]any{"state": s.state, "authorization": map[string]any{
			"type": "device_code", "url": "https://auth.example.com/device", "code": "WXYZ-1234",
			"interval": 1, "expiresAt": time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
		}}
	case "complete":
		if state != s.state {
			return refused(400, "invalid_authorization")
		}
		if s.declined {
			return refused(403, "authorization_denied")
		}
		if !s.approved {
			out := map[string]any{"status": "pending", "retry_after": 1}
			if next, ok := strings.CutSuffix(s.state, "-first"); ok {
				s.state, out["state"] = next+"-second", next+"-second"
			}
			return 200, out
		}
		s.state = ""
		out := map[string]any{"status": "connected", "credentials": s.give(strings.Split(state, "-")[1])}
		if !s.unlisted {
			out["models"] = models
		}
		return 200, out
	case "usage":
		if had.AccessToken == "" {
			return refused(401, "invalid_credentials")
		}
		return 200, map[string]any{"windows": []map[string]any{{"minutes": 300, "utilization": .42, "resets_at": time.Now().Add(time.Hour)}}}
	case "refresh":
		if s.down > 0 {
			s.down--
			return refused(502, "provider_error")
		}
		if had.RefreshToken == "" || had.RefreshToken != s.live {
			return refused(401, "reauthorization_required")
		}
		out := map[string]any{"credentials": s.give(had.Provider)}
		if !s.unlisted {
			out["models"] = models
		}
		return 200, out
	}
	return 404, map[string]any{"error": "not found"}
}

func subsLab(t *testing.T) (lab, *fakeSubs, *fakeWorker) {
	t.Helper()
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	w.subs = newFakeSubs()
	l := newLab(t, agents)
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right"}, nil, 201)
	return l, w.subs, w
}

func say(t *testing.T, l lab, text string) {
	t.Helper()
	labCall(t, l.ada, "POST", "agents/ops/messages", map[string]string{"text": text}, nil, 202)
}

func failedWith(t *testing.T, l lab, want string) {
	t.Helper()
	waitFor(t, "ops to say "+want, func() bool { return strings.Contains(hireOf(t, l.ada, "ops").Failed, want) })
}

func signIn(t *testing.T, b *browser, s *fakeSubs) {
	t.Helper()
	signInTo(t, b, s, subChatGPT)
}

// startSignIn starts a sign-in, and returns what finishing it is asked with.
func startSignIn(t *testing.T, b *browser, kind string) map[string]string {
	t.Helper()
	var start hireapi.SubConnect
	labCall(t, b, "POST", "agent-credentials/subscriptions/"+kind, nil, &start, 200)
	return map[string]string{"attempt": start.Attempt}
}

func signInTo(t *testing.T, b *browser, s *fakeSubs, kind string) {
	t.Helper()
	attempt := startSignIn(t, b, kind)
	s.approve()
	var done hireapi.SubFinished
	labCall(t, b, "POST", "agent-credentials/subscriptions/"+kind+"/finish", attempt, &done, 200)
	requiretest.That(t, done.Status == "connected", "sign-in finish: %+v", done)
}

func givenKey(t *testing.T, w *fakeWorker, n int) (workerModel, string) {
	t.Helper()
	turn := wantWorkerTurn(t, w, n)
	var key struct{ AccessToken string }
	requiretest.NoError(t, json.Unmarshal([]byte(turn.Key), &key))
	return turn.Model, key.AccessToken
}

func wantSubToken(t *testing.T, w *fakeWorker, idx int, want string) workerModel {
	t.Helper()
	m, tok := givenKey(t, w, idx)
	requiretest.That(t, tok == want, "turn %d token = %q, want %q", idx, tok, want)
	return m
}

func mineSub(t *testing.T, b *browser) hireapi.SavedItem {
	t.Helper()
	return item(*credentials(t, b).Mine, subChatGPT)
}

func opsPlan(t *testing.T, l lab, model string) hireapi.Settings {
	t.Helper()
	return hireapi.Settings{Name: "ops", UsePlan: hireOf(t, l.ada, "ops").Agent, PlanAt: mineSub(t, l.ada).At, Model: hireapi.Model{Provider: subChatGPT, Model: model}}
}

func TestSubscriptionLifecycleAndExplicitSelection(t *testing.T) {
	// Worker built without subscriptions offers none and rejects connect/create.
	noSub := newLab(t, newAgents(t, ""))
	requiretest.That(t, len(credentials(t, noSub.ada).Subscriptions) == 0, "offered subscriptions without SDK")
	runCalls(t,
		callCase{noSub.ada, "POST", subPath, nil, 400},
		callCase{noSub.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "scout", Model: hireapi.Model{Provider: subChatGPT}}, 400},
	)

	l, s, w := subsLab(t)
	subs := credentials(t, l.ada).Subscriptions
	requiretest.That(t, len(subs) == 2 && subs[0] == (hireapi.SubKind{ID: subChatGPT, Name: "ChatGPT", Usage: true}) && subs[1].ID == "xai_grok", "subs: %+v", subs)
	labCall(t, l.ada, "POST", "agent-credentials/subscriptions/anthropic_claude_code", nil, nil, 400)

	// Declined sign-in saves nothing and closes the attempt.
	attempt := startSignIn(t, l.ada, subChatGPT)
	s.set(func(s *fakeSubs) { s.declined = true })
	var errResp struct{ Error struct{ Code string } }
	labCall(t, l.ada, "POST", subPath+"/finish", attempt, &errResp, 409)
	requiretest.That(t, errResp.Error.Code == "denied", "declined code = %q", errResp.Error.Code)
	labCall(t, l.ada, "POST", subPath+"/finish", attempt, nil, 410)
	requiretest.That(t, len(*credentials(t, l.ada).Mine) == 0, "declined sign-in saved credential")

	// Device-code start never leaks state; pending polls survive provider state rotation; only starter finishes.
	var raw json.RawMessage
	var start hireapi.SubConnect
	labCall(t, l.ada, "POST", subPath, nil, &raw, 200)
	requiretest.That(t, json.Unmarshal(raw, &start) == nil && start.URL == "https://auth.example.com/device" && start.Code == "WXYZ-1234" && start.Name == "ChatGPT" && start.Interval == 1, "start: %s", raw)
	requiretest.That(t, !strings.Contains(string(raw), "state-"), "state leaked in response")
	assertNotStored(t, l, "state-")
	attempt = map[string]string{"attempt": start.Attempt}
	for range 2 {
		var out hireapi.SubFinished
		labCall(t, l.ada, "POST", subPath+"/finish", attempt, &out, 200)
		requiretest.That(t, out.Status == "pending" && out.RetryAfter == 1, "pending: %+v", out)
	}
	s.approve()
	labCall(t, l.bob, "POST", subPath+"/finish", attempt, nil, 410)
	var done hireapi.SubFinished
	labCall(t, l.ada, "POST", subPath+"/finish", attempt, &done, 200)
	requiretest.That(t, done.Status == "connected" && done.Account == "ada@example.com" && done.Name == "ChatGPT", "connected: %+v", done)
	labCall(t, l.ada, "POST", subPath+"/finish", attempt, nil, 410)
	assertNotStored(t, l, "at-1", "rt-1")

	got, theirs := mineSub(t, l.ada), credentials(t, l.bob)
	requiretest.That(t, got.Subscription && got.Name == "ChatGPT" && got.Account == "ada@example.com" && got.Model == subAstra && len(got.Models) == 2 && got.Models[1].ID == subSol && got.Reconnect == "", "Ada sub: %+v", got)
	requiretest.That(t, len(*theirs.Mine) == 0 && len(theirs.Org) == 0, "Bob creds: %+v", theirs)

	runCalls(t,
		callCase{l.ada, "POST", subPath, map[string]bool{"org": true}, 400},
		callCase{l.bob, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "bobs", Model: hireapi.Model{Provider: subChatGPT}}, 403},
		callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "team"}, 400},
		callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "team", KeySaved: true}, 400},
	)
	for _, name := range []string{"scout", "adas"} {
		var made consoleAgent
		labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: name, Model: hireapi.Model{Provider: subChatGPT}}, &made, 201)
		requiretest.That(t, made.Model == (hireapi.Model{Provider: subChatGPT, Model: subAstra}) && made.OwnKey && made.KeyFrom == "Ada Lovelace", "%s: %+v", name, made.Status)
	}
	requiretest.That(t, s.count("refresh") == 0, "refreshed %d times before message", s.count("refresh"))

	runCalls(t,
		callCase{l.ada, "PUT", "agents/ops", opsPlan(t, l, subSol), 200},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", Model: hireapi.Model{Model: "openai/gpt-0"}}, 400},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", Key: "sk-right", Model: hireapi.Model{Provider: subChatGPT}}, 400},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: subChatGPT, BaseURL: "https://example.com/v1"}}, 400},
	)
	ops := hireOf(t, l.ada, "ops")
	requiretest.That(t, ops.Model == (hireapi.Model{Provider: subChatGPT, Model: subSol}) && ops.KeyFrom == "Ada Lovelace" && slices.Equal(mineSub(t, l.ada).UsedBy, []string{"adas", "ops", "scout"}), "ops/UsedBy: %+v", ops.Status)

	say(t, l, "what shipped today?")
	requiretest.That(t, wantSubToken(t, w, 0, "at-1") == (workerModel{Provider: "subscription", Model: subSol}), "wrong worker model")
	offered := func(b *browser) (out []string) {
		var page struct {
			Providers []struct {
				ID     string
				Sub    bool
				Models []struct{ ID string }
			}
		}
		labCall(t, b, "GET", "agents", nil, &page, 200)
		for _, p := range page.Providers {
			if p.ID == subChatGPT && p.Sub {
				for _, m := range p.Models {
					out = append(out, m.ID)
				}
			}
		}
		return out
	}
	requiretest.That(t, slices.Equal(offered(l.ada), []string{subAstra, subSol}) && len(offered(l.bob)) == 0, "offered: Ada=%v Bob=%v", offered(l.ada), offered(l.bob))

	// Disconnect cancels an in-flight sign-in and stops hires on the subscription.
	attempt = startSignIn(t, l.ada, subChatGPT)
	labCall(t, l.ada, "DELETE", "agent-credentials/mine/"+subChatGPT, nil, nil, 200)
	s.approve()
	labCall(t, l.ada, "POST", subPath+"/finish", attempt, nil, 410)
	requiretest.That(t, len(*credentials(t, l.ada).Mine) == 0, "disconnect revived subscription")
	say(t, l, "anyone there?")
	failedWith(t, l, "subscription, which is gone")
	requiretest.That(t, !hireOf(t, l.ada, "ops").OwnKey, "ops kept OwnKey after removal")
}

func TestSubscriptionRenewalAndCatalogChanges(t *testing.T) {
	l, s, w := subsLab(t)
	s.set(func(s *fakeSubs) { s.lasts = 10 * time.Minute })
	signIn(t, l.ada, s)
	labCall(t, l.ada, "PUT", "agents/ops", opsPlan(t, l, subSol), nil, 200)

	// Expiring token refreshes before first message; unlisted catalog keeps prior models; renewed token is cached & sealed.
	s.set(func(s *fakeSubs) { s.unlisted, s.lasts = true, 10*24*time.Hour })
	say(t, l, "one")
	wantSubToken(t, w, 0, "at-2")
	say(t, l, "two")
	wantSubToken(t, w, 1, "at-2")
	got := mineSub(t, l.ada)
	requiretest.That(t, s.count("refresh") == 1 && len(got.Models) == 2 && got.Model == subAstra, "unlisted renewal: refreshes=%d %+v", s.count("refresh"), got)
	assertNotStored(t, l, "at-2", "rt-2")

	// Transient provider outage keeps using the still-valid token. Signing in again while a message is
	// being worked on would refuse that message, so it finishes first.
	waitFor(t, "the last message to be finished with", func() bool { return hireOf(t, l.ada, "ops").Waiting == 0 })
	s.set(func(s *fakeSubs) { s.unlisted, s.lasts, s.down = false, 10*time.Minute, 1 })
	signIn(t, l.ada, s)
	labCall(t, l.ada, "PUT", "agents/ops", opsPlan(t, l, subSol), nil, 200)
	say(t, l, "three")
	wantSubToken(t, w, 2, "at-3")

	// Narrowed catalog updates default model for new hires; empty catalog blocks messaging.
	s.set(func(s *fakeSubs) { s.serves = []string{subSol} })
	say(t, l, "four")
	wantSubToken(t, w, 3, "at-4")
	got = mineSub(t, l.ada)
	requiretest.That(t, len(got.Models) == 1 && got.Model == subSol, "narrowed renewal: %+v", got)
	var made consoleAgent
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "scout", Model: hireapi.Model{Provider: subChatGPT}}, &made, 201)
	requiretest.That(t, made.Model.Model == subSol, "new hire default = %q", made.Model.Model)

	s.set(func(s *fakeSubs) { s.serves = []string{} })
	say(t, l, "five")
	failedWith(t, l, "subscription does not serve")
	got = mineSub(t, l.ada)
	requiretest.That(t, len(got.Models) == 0 && got.Model == "", "empty catalog: %+v", got)

	// Revoked refresh marks reconnect required and blocks new hires until re-signed in.
	s.set(func(s *fakeSubs) { s.serves, s.live = nil, "" })
	say(t, l, "six")
	failedWith(t, l, "ChatGPT sign-in ended: sign in again")
	requiretest.That(t, mineSub(t, l.ada).Reconnect == "sign_in", "ended sub: %+v", mineSub(t, l.ada))
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "late"}, nil, 400)

	s.set(func(s *fakeSubs) { s.lasts = 10 * 24 * time.Hour })
	signIn(t, l.ada, s)
	labCall(t, l.ada, "PUT", "agents/ops", opsPlan(t, l, subSol), nil, 200)
	say(t, l, "seven")
	waitFor(t, "ops answers on renewed sign-in", func() bool {
		given := w.Given()
		last := given[len(given)-1]
		return strings.Contains(last.Key, "at-6") && strings.Contains(last.Text, "seven")
	})
	got = mineSub(t, l.ada)
	requiretest.That(t, got.Reconnect == "" && slices.Equal(got.UsedBy, []string{"ops", "scout"}), "reconnected sub: %+v", got)

	// Fresh sign-in with unlisted models keeps empty catalog and blocks implicit hires.
	s.set(func(s *fakeSubs) { s.unlisted = true })
	labCall(t, l.ada, "DELETE", "agent-credentials/mine/"+subChatGPT, nil, nil, 200)
	signIn(t, l.ada, s)
	got = mineSub(t, l.ada)
	requiretest.That(t, got.Subscription && len(got.Models) == 0 && got.Reconnect == "", "fresh unlisted: %+v", got)
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "late"}, nil, 400)
}

func TestMachineSubscriptionSignIn(t *testing.T) {
	l, s, _ := subsLab(t)
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	ask := map[string]string{"kind": "xai_grok"}

	var has hireapi.Credentials
	var start hireapi.SubConnect
	var done hireapi.SubFinished
	must(t, laptop.Client, "agents/credentials/list", struct{}{}, &has)
	must(t, laptop.Client, "agents/credentials/connect", ask, &start)
	ask["attempt"] = start.Attempt
	must(t, laptop.Client, "agents/credentials/connect/finish", ask, &done)
	requiretest.That(t, len(has.Subscriptions) == 2 && start.Code != "" && start.URL != "" && start.Kind == "xai_grok" && done.Status == "pending", "start/pending: %+v %+v", start, done)

	s.approve()
	must(t, laptop.Client, "agents/credentials/connect/finish", ask, &done)
	requiretest.That(t, done.Status == "connected" && done.Account == "ada@example.com", "connected: %+v", done)
	got := item(*credentials(t, l.ada).Mine, "xai_grok")
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "scout", Model: hireapi.Model{Provider: "xai_grok"}})
	made := hireOf(t, l.ada, "scout")
	requiretest.That(t, got.Subscription && got.Name == "Grok" && made.Model.Provider == "xai_grok" && made.KeyFrom == "Ada Lovelace", "created: %+v %+v", got, made)

	bobbox := l.add(l.invite(l.bob), &fakeMachine{name: "bobbox"}, agentapi.AcceptOrg)
	var perr *agentapi.Error
	err := bobbox.Post(t.Context(), "agents/credentials/connect/finish", ask, &done)
	must(t, bobbox.Client, "agents/credentials/list", struct{}{}, &has)
	requiretest.That(t, errors.As(err, &perr) && perr.Code == "expired" && len(*has.Mine) == 0, "Bob: %v %+v", err, has.Mine)
}

// A person's plan pays for a hire only by the sign-in they put on it, whoever messages it: nobody else puts it there,
// and signing in again is not saying so again.
func TestAPlanPaysOnlyByTheSignInItsPersonPutOnTheHire(t *testing.T) {
	l, s, w := subsLab(t)
	signIn(t, l.ada, s)
	plan := opsPlan(t, l, subSol)
	noUse, badAt := plan, plan
	noUse.UsePlan, badAt.PlanAt = "", plan.PlanAt.Add(time.Second)
	runCalls(t,
		callCase{l.bob, "PUT", "agents/ops", plan, 403},
		callCase{l.ada, "PUT", "agents/ops", noUse, 400},
		callCase{l.ada, "PUT", "agents/ops", badAt, 400},
		callCase{l.ada, "PUT", "agents/ops", plan, 200},
		callCase{l.ada, "PUT", "agents/ops", hireapi.Settings{Model: hireapi.Model{Model: subAstra}}, 400},
	)
	// Another owner has no such plan, and Ada's is not theirs to choose.
	requiretest.Equal(t, l.ada.call("POST", "people/"+l.bob.me().User.ID+"/role?org=lab", true, map[string]string{"role": "owner"}, nil), http.StatusNoContent)
	labCall(t, l.bob, "PUT", "agents/ops", plan, nil, 400)
	a := hireOf(t, l.bob, "ops")
	requiretest.That(t, a.OwnKey && a.KeyFrom == "Ada Lovelace" && a.Model == plan.Model, "sub state: %+v", a.Status)

	resume := stallWorker(t, w)
	labCall(t, l.bob, "POST", "agents/ops/messages", map[string]string{"text": "stall once"}, nil, 202)
	<-w.Stalled
	back := hireapi.Settings{Key: "sk-ant-right"}
	labCall(t, l.ada, "PUT", "agents/ops", back, nil, 409)
	resume()
	wantSubToken(t, w, 0, "at-1")
	waitFor(t, "turn finished", func() bool { return hireOf(t, l.ada, "ops").Waiting == 0 })

	signIn(t, l.ada, s)
	say(t, l, "again?")
	failedWith(t, l, "sign-in changed")
	requiretest.Equal(t, len(w.Given()), 1)
	runCalls(t,
		callCase{l.ada, "PUT", "agents/ops", plan, 400},
		callCase{l.ada, "PUT", "agents/ops", opsPlan(t, l, subSol), 200},
		callCase{l.ada, "PUT", "agents/ops", back, 200},
	)
	a = hireOf(t, l.ada, "ops")
	requiretest.That(t, a.OwnKey && a.KeyFrom == "" && a.Provider != subChatGPT, "not back on key: %+v", a.Status)
}

func TestNamedSubscriptionsStayPrivateAndPinConsentToTheirSignIn(t *testing.T) {
	l, s, w := subsLab(t)
	start := func(body map[string]any) hireapi.SubConnect {
		var out hireapi.SubConnect
		labCall(t, l.ada, "POST", subPath, body, &out, 200)
		requiretest.That(t, out.Attempt != "", "missing attempt token")
		return out
	}
	finish := func(b *browser, a hireapi.SubConnect, want int) {
		labCall(t, b, "POST", subPath+"/finish", map[string]string{"attempt": a.Attempt}, nil, want)
	}
	connect := func(body map[string]any) {
		a := start(body)
		s.approve()
		finish(l.ada, a, 200)
	}

	stale := start(map[string]any{"add": true, "label": "Abandoned"})
	first := start(map[string]any{"add": true, "label": "First"})
	finish(l.ada, stale, 410)
	finish(l.bob, first, 410)
	requiretest.That(t, s.count("complete") == 0, "stale or peer attempt reached provider")
	s.approve()
	finish(l.ada, first, 200)
	connect(map[string]any{"add": true, "label": "Second"})

	mine := *credentials(t, l.ada).Mine
	requiretest.That(t, len(mine) == 2 && len(*credentials(t, l.bob).Mine) == 0, "private inventory: %+v", mine)
	second := mine[slices.IndexFunc(mine, func(i hireapi.SavedItem) bool { return i.Label == "Second" })]
	path := "agent-credentials/mine/" + second.ID

	var usage struct {
		Windows []struct{ Utilization float64 }
	}
	runCalls(t,
		callCase{l.bob, "POST", path + "/usage", nil, 404},
		callCase{l.bob, "DELETE", path, nil, 404},
	)
	requiretest.That(t, s.count("usage") == 0, "peer usage reached provider")
	labCall(t, l.ada, "POST", path+"/usage", nil, &usage, 200)
	requiretest.That(t, len(usage.Windows) == 1 && usage.Windows[0].Utilization == .42, "own usage: %+v", usage)

	edit := hireapi.Settings{Model: hireapi.Model{Provider: subChatGPT, Model: subAstra, Credential: second.ID}, UsePlan: hireOf(t, l.ada, "ops").Agent, PlanAt: second.At}
	labCall(t, l.ada, "PUT", "agents/ops", edit, nil, 200)
	say(t, l, "on second account")
	wantSubToken(t, w, 0, "at-2")

	labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "scout", Model: edit.Model, PlanAt: second.At}, nil, 201)
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "plan-laptop"}, agentapi.AcceptOrg)
	fromCLI := hireapi.Settings{Name: "scout", Model: hireapi.Model{Provider: subChatGPT, Model: subSol}}
	l.approved(t, laptop.Client, "agents/edit", fromCLI)
	changed := hireOf(t, l.ada, "scout")
	requiretest.That(t, changed.Model.Credential == second.ID && changed.Model.Model == subSol, "CLI edit: %+v", changed.Model)

	// Reconnecting invalidates prior consent for CLI edits, messaging, and stale PUTs.
	connect(map[string]any{"slot": second.ID})
	fromCLI.Model.Model = subAstra
	ask, done := asking(t, laptop.Client, func(c agentapi.Client) error { return c.Post(t.Context(), "agents/edit", fromCLI, nil) })
	requiretest.Equal(t, decide(l.ada, ask, true), http.StatusNoContent)
	err := finished(t, "a stale edit", done)
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "sign-in changed"), "old consent reused: %v", err)
	say(t, l, "do not infer new consent")
	failedWith(t, l, "sign-in changed")
	labCall(t, l.ada, "PUT", "agents/ops", edit, nil, 400)

	// Disconnect invalidates an in-flight reconnect attempt without touching other accounts.
	pending := start(map[string]any{"slot": second.ID})
	labCall(t, l.ada, "DELETE", path, nil, nil, 200)
	s.approve()
	finish(l.ada, pending, 410)
	requiretest.That(t, len(*credentials(t, l.ada).Mine) == 1, "disconnect revived slot or removed first account")
}
