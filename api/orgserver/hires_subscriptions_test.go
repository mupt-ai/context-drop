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

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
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

func (s *fakeSubs) set(fn func(*fakeSubs)) { s.mu.Lock(); defer s.mu.Unlock(); fn(s) }
func (s *fakeSubs) approve()               { s.set(func(s *fakeSubs) { s.approved = true }) }
func (s *fakeSubs) count(what string) int  { s.mu.Lock(); defer s.mu.Unlock(); return s.asked[what] }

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
	withModels := func(out map[string]any) map[string]any {
		if !s.unlisted {
			models := []string{subAstra, subSol}
			if s.serves != nil {
				models = s.serves
			}
			out["models"] = models
		}
		return out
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
		switch {
		case state != s.state:
			return refused(400, "invalid_authorization")
		case s.declined:
			return refused(403, "authorization_denied")
		case !s.approved:
			out := map[string]any{"status": "pending", "retry_after": 1}
			if next, ok := strings.CutSuffix(s.state, "-first"); ok {
				s.state, out["state"] = next+"-second", next+"-second"
			}
			return 200, out
		}
		s.state = ""
		return 200, withModels(map[string]any{"status": "connected", "credentials": s.give(strings.Split(state, "-")[1])})
	case "usage":
		var had struct{ AccessToken string }
		_ = json.Unmarshal(given, &had)
		if had.AccessToken == "" {
			return refused(401, "invalid_credentials")
		}
		return 200, map[string]any{"windows": []map[string]any{{"minutes": 300, "utilization": .42, "resets_at": time.Now().Add(time.Hour)}}}
	case "refresh":
		var had struct{ Provider, RefreshToken string }
		_ = json.Unmarshal(given, &had)
		if s.down > 0 {
			s.down--
			return refused(502, "provider_error")
		}
		if had.RefreshToken == "" || had.RefreshToken != s.live {
			return refused(401, "reauthorization_required")
		}
		return 200, withModels(map[string]any{"credentials": s.give(had.Provider)})
	}
	return 404, map[string]any{"error": "not found"}
}

func subsLab(t *testing.T) (lab, *fakeSubs, *fakeWorker) {
	t.Helper()
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	w.subs = newFakeSubs()
	l := newLab(t, agents)
	labCall(t, l.ada, "POST", "agents", hires.Settings{Name: "ops", Key: "sk-ant-right"}, nil, 201)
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

func signIn(t *testing.T, b *browser, s *fakeSubs) { t.Helper(); signInTo(t, b, s, subChatGPT) }

func signInTo(t *testing.T, b *browser, s *fakeSubs, kind string) {
	t.Helper()
	labCall(t, b, "POST", "agent-credentials/subscriptions/"+kind, nil, nil, 200)
	s.approve()
	var done hires.SubFinished
	labCall(t, b, "POST", "agent-credentials/subscriptions/"+kind+"/finish", nil, &done, 200)
	require.That(t, done.Status == "connected", "sign-in finish: %+v", done)
}

func givenKey(t *testing.T, w *fakeWorker, n int) (workerModel, string) {
	t.Helper()
	turn := wantWorkerTurn(t, w, n)
	var key struct{ AccessToken string }
	require.NoError(t, json.Unmarshal([]byte(turn.Key), &key))
	return turn.Model, key.AccessToken
}

func wantSubToken(t *testing.T, w *fakeWorker, idx int, want string) workerModel {
	t.Helper()
	m, tok := givenKey(t, w, idx)
	require.That(t, tok == want, "turn %d token = %q, want %q", idx, tok, want)
	return m
}

func mineSub(t *testing.T, b *browser) hires.SavedItem {
	t.Helper()
	return item(*credentials(t, b).Mine, subChatGPT)
}

func opsPlan(t *testing.T, l lab, model string) hires.Settings {
	t.Helper()
	return hires.Settings{Name: "ops", UsePlan: hireOf(t, l.ada, "ops").Agent, PlanAt: mineSub(t, l.ada).At, Model: hires.Model{Provider: subChatGPT, Model: model}}
}

func TestSubscriptionRequiresExplicitSelectionByItsPayer(t *testing.T) {
	l, s, w := subsLab(t)
	subs := credentials(t, l.ada).Subscriptions
	require.That(t, len(subs) == 2 && subs[0] == (hires.SubKind{ID: subChatGPT, Name: "ChatGPT", Usage: true}) && subs[1].ID == "xai_grok", "subs: %+v", subs)
	labCall(t, l.ada, "POST", "agent-credentials/subscriptions/anthropic_claude_code", nil, nil, 400)

	var raw json.RawMessage
	var start hires.SubConnect
	labCall(t, l.ada, "POST", subPath, nil, &raw, 200)
	require.That(t, json.Unmarshal(raw, &start) == nil && start.URL == "https://auth.example.com/device" && start.Code == "WXYZ-1234" && start.Name == "ChatGPT" && start.Interval == 1, "start: %s", raw)
	require.That(t, !strings.Contains(string(raw), "state-"), "state leaked in response")
	assertNotStored(t, l, "state-")
	for range 2 {
		var out hires.SubFinished
		labCall(t, l.ada, "POST", subPath+"/finish", nil, &out, 200)
		require.That(t, out.Status == "pending" && out.RetryAfter == 1, "pending: %+v", out)
	}
	s.approve()
	labCall(t, l.bob, "POST", subPath+"/finish", nil, nil, 410)
	var done hires.SubFinished
	labCall(t, l.ada, "POST", subPath+"/finish", nil, &done, 200)
	require.That(t, done.Status == "connected" && done.Account == "ada@example.com" && done.Name == "ChatGPT", "connected: %+v", done)
	labCall(t, l.ada, "POST", subPath+"/finish", nil, nil, 410)
	assertNotStored(t, l, "at-1", "rt-1")

	got := mineSub(t, l.ada)
	require.That(t, got.Subscription && got.Name == "ChatGPT" && got.Account == "ada@example.com" && got.Model == subAstra && len(got.Models) == 2 && got.Models[1].ID == subSol && got.Reconnect == "", "Ada sub: %+v", got)
	theirs := credentials(t, l.bob)
	require.That(t, len(*theirs.Mine) == 0 && len(theirs.Org) == 0, "Bob creds: %+v", theirs)

	runCalls(t,
		callCase{l.ada, "POST", subPath, map[string]bool{"org": true}, 400},
		callCase{l.bob, "POST", "agents", hires.Settings{Name: "bobs", Model: hires.Model{Provider: subChatGPT}}, 400},
		callCase{l.ada, "POST", "agents", hires.Settings{Name: "team"}, 400},
		callCase{l.ada, "POST", "agents", hires.Settings{Name: "team", KeySaved: true}, 400},
	)
	for _, name := range []string{"scout", "adas"} {
		var made consoleAgent
		labCall(t, l.ada, "POST", "agents", hires.Settings{Name: name, Model: hires.Model{Provider: subChatGPT}}, &made, 201)
		require.That(t, made.Model == (hires.Model{Provider: subChatGPT, Model: subAstra}) && made.OwnKey && made.KeyFrom == "Ada Lovelace", "%s: %+v", name, made.Status)
	}
	require.That(t, s.count("refresh") == 0, "refreshed %d times before message", s.count("refresh"))

	runCalls(t,
		callCase{l.ada, "PUT", "agents/ops", opsPlan(t, l, subSol), 200},
		callCase{l.ada, "PUT", "agents/ops", hires.Settings{Name: "ops", Model: hires.Model{Model: "openai/gpt-0"}}, 400},
		callCase{l.ada, "PUT", "agents/ops", hires.Settings{Name: "ops", Key: "sk-right", Model: hires.Model{Provider: subChatGPT}}, 400},
		callCase{l.ada, "PUT", "agents/ops", hires.Settings{Name: "ops", Model: hires.Model{Provider: subChatGPT, BaseURL: "https://example.com/v1"}}, 400},
	)
	ops := hireOf(t, l.ada, "ops")
	require.That(t, ops.Model == (hires.Model{Provider: subChatGPT, Model: subSol}) && ops.KeyFrom == "Ada Lovelace", "ops: %+v", ops.Status)
	require.That(t, slices.Equal(mineSub(t, l.ada).UsedBy, []string{"adas", "ops", "scout"}), "UsedBy: %v", mineSub(t, l.ada).UsedBy)

	say(t, l, "what shipped today?")
	require.That(t, wantSubToken(t, w, 0, "at-1") == (workerModel{Provider: "subscription", Model: subSol}), "wrong worker model")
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
	require.That(t, slices.Equal(offered(l.ada), []string{subAstra, subSol}) && len(offered(l.bob)) == 0, "offered: Ada=%v Bob=%v", offered(l.ada), offered(l.bob))
}

func TestSubscriptionRenewalAndCatalogChanges(t *testing.T) {
	setupExpiring := func(t *testing.T, model string) (lab, *fakeSubs, *fakeWorker) {
		t.Helper()
		l, s, w := subsLab(t)
		s.set(func(s *fakeSubs) { s.lasts = 10 * time.Minute })
		signIn(t, l.ada, s)
		labCall(t, l.ada, "PUT", "agents/ops", opsPlan(t, l, model), nil, 200)
		return l, s, w
	}

	t.Run("token_lifecycle", func(t *testing.T) {
		l, s, w := setupExpiring(t, "")
		s.set(func(s *fakeSubs) { s.lasts = 10 * 24 * time.Hour })
		say(t, l, "one")
		wantSubToken(t, w, 0, "at-2")
		say(t, l, "two")
		wantSubToken(t, w, 1, "at-2")
		require.That(t, s.count("refresh") == 1, "refreshes = %d, want 1", s.count("refresh"))
		assertNotStored(t, l, "at-2", "rt-2")

		// Transient provider error keeps using the still-valid token; revoked refresh marks reconnect required.
		s.set(func(s *fakeSubs) { s.lasts, s.down = 10*time.Minute, 1 })
		signIn(t, l.ada, s)
		say(t, l, "three")
		wantSubToken(t, w, 2, "at-3")

		s.set(func(s *fakeSubs) { s.live = "" })
		say(t, l, "four")
		failedWith(t, l, "ChatGPT sign-in ended: sign in again")
		require.That(t, mineSub(t, l.ada).Reconnect == "sign_in", "ended sub: %+v", mineSub(t, l.ada))
		labCall(t, l.ada, "POST", "agents", hires.Settings{Name: "late"}, nil, 400)

		s.set(func(s *fakeSubs) { s.lasts = 10 * 24 * time.Hour })
		signIn(t, l.ada, s)
		say(t, l, "five")
		waitFor(t, "ops answers on renewed sign-in", func() bool {
			given := w.Given()
			last := given[len(given)-1]
			return strings.Contains(last.Key, "at-4") && strings.Contains(last.Text, "five")
		})
		got := mineSub(t, l.ada)
		require.That(t, got.Reconnect == "" && slices.Equal(got.UsedBy, []string{"ops"}), "reconnected sub: %+v", got)
	})

	t.Run("model_catalog", func(t *testing.T) {
		l, s, w := setupExpiring(t, subSol)
		s.set(func(s *fakeSubs) { s.unlisted = true })
		say(t, l, "one")
		wantSubToken(t, w, 0, "at-2")
		got := mineSub(t, l.ada)
		require.That(t, len(got.Models) == 2 && got.Model == subAstra, "unlisted renewal: %+v", got)

		s.set(func(s *fakeSubs) { s.unlisted, s.serves = false, []string{subSol} })
		say(t, l, "two")
		wantSubToken(t, w, 1, "at-3")
		got = mineSub(t, l.ada)
		require.That(t, len(got.Models) == 1 && got.Model == subSol, "narrowed renewal: %+v", got)
		var made consoleAgent
		labCall(t, l.ada, "POST", "agents", hires.Settings{Name: "scout", Model: hires.Model{Provider: subChatGPT}}, &made, 201)
		require.That(t, made.Model.Model == subSol, "new hire default = %q", made.Model.Model)

		s.set(func(s *fakeSubs) { s.serves = []string{} })
		say(t, l, "three")
		failedWith(t, l, "subscription does not serve")
		got = mineSub(t, l.ada)
		require.That(t, len(got.Models) == 0 && got.Model == "", "empty catalog: %+v", got)

		s.set(func(s *fakeSubs) { s.unlisted, s.lasts = true, 10*24*time.Hour })
		labCall(t, l.ada, "DELETE", "agent-credentials/mine/"+subChatGPT, nil, nil, 200)
		signIn(t, l.ada, s)
		got = mineSub(t, l.ada)
		require.That(t, got.Subscription && len(got.Models) == 0 && got.Reconnect == "", "fresh unlisted: %+v", got)
		labCall(t, l.ada, "POST", "agents", hires.Settings{Name: "late"}, nil, 400)
	})
}

func TestSubscriptionDeclinedAndDisconnected(t *testing.T) {
	l, s, _ := subsLab(t)
	labCall(t, l.ada, "POST", subPath, nil, nil, 200)
	s.set(func(s *fakeSubs) { s.declined = true })
	var errResp struct{ Error struct{ Code string } }
	labCall(t, l.ada, "POST", subPath+"/finish", nil, &errResp, 409)
	require.That(t, errResp.Error.Code == "denied", "declined code = %q", errResp.Error.Code)
	labCall(t, l.ada, "POST", subPath+"/finish", nil, nil, 410)
	require.That(t, len(*credentials(t, l.ada).Mine) == 0, "declined sign-in saved credential")

	signIn(t, l.ada, s)
	labCall(t, l.ada, "PUT", "agents/ops", opsPlan(t, l, ""), nil, 200)
	require.That(t, hireOf(t, l.ada, "ops").Model.Provider == subChatGPT, "ops not on subscription")
	// Disconnect cancels an in-flight sign-in and stops hires on the subscription.
	runCalls(t,
		callCase{l.ada, "POST", subPath, nil, 200},
		callCase{l.ada, "DELETE", "agent-credentials/mine/" + subChatGPT, nil, 200},
	)
	s.approve()
	labCall(t, l.ada, "POST", subPath+"/finish", nil, nil, 410)
	require.That(t, len(*credentials(t, l.ada).Mine) == 0, "disconnect revived subscription")
	say(t, l, "anyone there?")
	failedWith(t, l, "subscription, which is gone")
	require.That(t, !hireOf(t, l.ada, "ops").OwnKey, "ops kept OwnKey after removal")
}

func TestWorkerWithoutSubscriptionsOffersNone(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	require.That(t, len(credentials(t, l.ada).Subscriptions) == 0, "offered subscriptions without SDK")
	runCalls(t,
		callCase{l.ada, "POST", subPath, nil, 400},
		callCase{l.ada, "POST", "agents", hires.Settings{Name: "scout", Model: hires.Model{Provider: subChatGPT}}, 400},
	)
}

func TestMachineSubscriptionSignIn(t *testing.T) {
	l, s, _ := subsLab(t)
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	ask := map[string]string{"kind": "xai_grok"}

	var has hires.Credentials
	must(t, laptop.Client, "agents/credentials/list", struct{}{}, &has)
	require.That(t, len(has.Subscriptions) == 2, "subs: %+v", has.Subscriptions)
	var start hires.SubConnect
	must(t, laptop.Client, "agents/credentials/connect", ask, &start)
	require.That(t, start.Code != "" && start.URL != "" && start.Kind == "xai_grok", "connect: %+v", start)
	var done hires.SubFinished
	must(t, laptop.Client, "agents/credentials/connect/finish", ask, &done)
	require.That(t, done.Status == "pending", "pending: %+v", done)
	s.approve()
	must(t, laptop.Client, "agents/credentials/connect/finish", ask, &done)
	require.That(t, done.Status == "connected" && done.Account == "ada@example.com", "connected: %+v", done)
	got := item(*credentials(t, l.ada).Mine, "xai_grok")
	require.That(t, got.Subscription && got.Name == "Grok", "console creds: %+v", got)
	var made hires.Status
	must(t, laptop.Client, "agents/create", hires.Settings{Name: "scout", Model: hires.Model{Provider: "xai_grok"}}, &made)
	require.That(t, made.Model.Provider == "xai_grok" && made.KeyFrom == "Ada Lovelace", "create: %+v", made)

	bobbox := l.add(l.invite(l.bob), &fakeMachine{name: "bobbox"}, pool.AcceptOrg)
	var perr *pool.Error
	err := bobbox.Post(t.Context(), "agents/credentials/connect/finish", ask, &done)
	require.That(t, errors.As(err, &perr) && perr.Code == "expired", "Bob finish: %v", err)
	must(t, bobbox.Client, "agents/credentials/list", struct{}{}, &has)
	require.That(t, len(*has.Mine) == 0, "Bob creds: %+v", has.Mine)
}

func TestLegacyHireSubscriptionRules(t *testing.T) {
	t.Run("shared_cannot_reuse_legacy_sign_in", func(t *testing.T) {
		l, s, w := subsLab(t)
		signIn(t, l.ada, s)
		labCall(t, l.ada, "PUT", "agents/ops", opsPlan(t, l, ""), nil, 200)
		setAgentState(t, l, "ops", func(a map[string]any) { delete(a, "permissions") })
		labCall(t, l.ada, "PUT", "agents/ops", hires.Settings{Name: "ops", Model: hires.Model{Provider: subChatGPT, Model: subSol}}, nil, 400)
		say(t, l, "test")
		failedWith(t, l, "subscription requires payer control")
		require.That(t, len(w.Given()) == 0 && s.count("refresh") == 0, "legacy shared plan reached worker")
	})

	for _, personal := range []bool{false, true} {
		t.Run(fmt.Sprintf("switch_personal=%v", personal), func(t *testing.T) {
			l, s, w := subsLab(t)
			signIn(t, l.ada, s)
			setAgentState(t, l, "ops", func(a map[string]any) {
				delete(a, "permissions")
				a["personal"], a["machines"] = personal, []string{"desk"}
			})
			before := hireOf(t, l.ada, "ops")
			plan := opsPlan(t, l, subSol)
			noUse, badAt := plan, plan
			noUse.UsePlan, badAt.PlanAt = "", plan.PlanAt.Add(time.Second)

			runCalls(t,
				callCase{l.bob, "PUT", "agents/ops", plan, 403},
				callCase{l.ada, "PUT", "agents/ops", noUse, 400},
				callCase{l.ada, "PUT", "agents/ops", badAt, 400},
				callCase{l.ada, "PUT", "agents/ops", plan, 200},
				callCase{l.ada, "PUT", "agents/ops", hires.Settings{Model: hires.Model{Model: subAstra}}, 400},
			)
			check := func() consoleAgent {
				a := hireOf(t, l.ada, "ops")
				require.That(t, a.Agent == before.Agent && a.Permissions == before.Permissions && slices.Equal(a.Machines, before.Machines) && a.People == before.People, "changed identity or permissions")
				return a
			}
			a := check()
			require.That(t, a.OwnKey && a.KeyFrom == "Ada Lovelace" && a.Model == plan.Model, "sub state: %+v", a.Status)

			resume := stallWorker(t, w)
			say(t, l, "stall once")
			waitSignal(t, w.Stalled, "worker start")
			back := hires.Settings{Key: "sk-ant-right"}
			say(t, l, "queued")
			labCall(t, l.ada, "PUT", "agents/ops", back, nil, 409)
			resume()
			wantSubToken(t, w, 0, "at-1")
			waitFor(t, "turn finished", func() bool { return check().Waiting == 0 })

			if !personal {
				signIn(t, l.ada, s)
				require.That(t, !check().OwnKey, "reconnected without consent")
				runCalls(t,
					callCase{l.ada, "PUT", "agents/ops", plan, 400},
					callCase{l.ada, "PUT", "agents/ops", opsPlan(t, l, subSol), 200},
				)
			}
			labCall(t, l.ada, "PUT", "agents/ops", back, nil, 200)
			a = check()
			require.That(t, a.OwnKey && a.KeyFrom == "" && a.Provider != subChatGPT, "not back on key: %+v", a.Status)
		})
	}
}

func TestNamedSubscriptionsStayPrivateAndPinConsentToTheirSignIn(t *testing.T) {
	l, s, w := subsLab(t)
	start := func(body map[string]any) hires.SubConnect {
		var out hires.SubConnect
		labCall(t, l.ada, "POST", subPath, body, &out, 200)
		require.That(t, out.Attempt != "", "missing attempt token")
		return out
	}
	finish := func(b *browser, a hires.SubConnect, want int) {
		labCall(t, b, "POST", subPath+"/finish", map[string]string{"attempt": a.Attempt}, nil, want)
	}

	stale := start(map[string]any{"add": true, "label": "Abandoned"})
	first := start(map[string]any{"add": true, "label": "First"})
	finish(l.ada, stale, 410)
	finish(l.bob, first, 410)
	require.That(t, s.count("complete") == 0, "stale or peer attempt reached provider")
	s.approve()
	finish(l.ada, first, 200)
	sec := start(map[string]any{"add": true, "label": "Second"})
	s.approve()
	finish(l.ada, sec, 200)

	mine := *credentials(t, l.ada).Mine
	require.That(t, len(mine) == 2 && len(*credentials(t, l.bob).Mine) == 0, "private inventory: %+v", mine)
	second := mine[slices.IndexFunc(mine, func(i hires.SavedItem) bool { return i.Label == "Second" })]
	path := "agent-credentials/mine/" + second.ID

	var usage struct {
		Windows []struct {
			Minutes     int
			Utilization float64
		}
	}
	runCalls(t,
		callCase{l.bob, "POST", path + "/usage", nil, 404},
		callCase{l.bob, "DELETE", path, nil, 404},
	)
	require.That(t, s.count("usage") == 0, "peer usage reached provider")
	labCall(t, l.ada, "POST", path+"/usage", nil, &usage, 200)
	require.That(t, len(usage.Windows) == 1 && usage.Windows[0].Utilization == .42, "own usage: %+v", usage)

	edit := hires.Settings{Model: hires.Model{Provider: subChatGPT, Model: subAstra, Credential: second.ID}, UsePlan: hireOf(t, l.ada, "ops").Agent, PlanAt: second.At}
	labCall(t, l.ada, "PUT", "agents/ops", edit, nil, 200)
	say(t, l, "on second account")
	wantSubToken(t, w, 0, "at-2")

	labCall(t, l.ada, "POST", "agents", hires.Settings{Name: "scout", Model: edit.Model, PlanAt: second.At}, nil, 201)
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "plan-laptop"}, pool.AcceptOrg)
	fromCLI := hires.Settings{Name: "scout", Model: hires.Model{Provider: subChatGPT, Model: subSol}}
	var changed hires.Status
	must(t, laptop.Client, "agents/edit", fromCLI, &changed)
	require.That(t, changed.Model.Credential == second.ID && changed.Model.Model == subSol, "CLI edit: %+v", changed.Model)

	// Reconnecting invalidates prior consent for CLI edits, messaging, and stale PUTs.
	again := start(map[string]any{"slot": second.ID})
	s.approve()
	finish(l.ada, again, 200)
	fromCLI.Model.Model = subAstra
	err := laptop.Post(t.Context(), "agents/edit", fromCLI, nil)
	require.That(t, err != nil && strings.Contains(err.Error(), "sign-in changed"), "old consent reused: %v", err)
	say(t, l, "do not infer new consent")
	failedWith(t, l, "sign-in changed")
	labCall(t, l.ada, "PUT", "agents/ops", edit, nil, 400)

	// Disconnect invalidates an in-flight reconnect attempt without touching other accounts.
	pending := start(map[string]any{"slot": second.ID})
	labCall(t, l.ada, "DELETE", path, nil, nil, 200)
	s.approve()
	finish(l.ada, pending, 410)
	require.That(t, len(*credentials(t, l.ada).Mine) == 1, "disconnect revived slot or removed first account")
}
