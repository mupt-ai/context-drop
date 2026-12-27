package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
)

// fakeSubs stands in for Dari's SDK in the hires' worker, and for the one provider behind it: it signs a
// person in with a code, renews what it gave, and ends a sign-in, as a provider does. It keeps nothing of a
// person's between calls but what the provider itself would: which sign-ins it gave and has not ended.
type fakeSubs struct {
	mu sync.Mutex
	// approved is whether the person has typed the code, and declined whether they said no.
	approved, declined bool
	// state is the state the provider is asked with now: it changes once, as some providers' does.
	state string
	// n counts the sign-ins given, and live is the refresh token of the one that still renews.
	n    int
	live string
	// lasts is how long what it gives lasts.
	lasts time.Duration
	// asked counts the calls of each kind.
	asked map[string]int
	// down makes the provider fail that many renewals, as one that is not answering does.
	down int
	// serves is what a subscription serves, where that is not the usual two, and unlisted leaves it out of an
	// answer, as when it could not be listed.
	serves   []string
	unlisted bool
}

const (
	subChatGPT = "openai_codex"
	subAstra   = "openai/gpt-6.3-astra"
	subSol     = "openai/gpt-6.2-sol"
)

func newFakeSubs() *fakeSubs {
	return &fakeSubs{lasts: 10 * 24 * time.Hour, asked: map[string]int{}}
}

func (s *fakeSubs) set(fn func(*fakeSubs)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func (s *fakeSubs) count(what string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[what]
}

// give makes the next sign-in, which ends the one before it for renewing.
func (s *fakeSubs) give(provider string) map[string]any {
	s.n++
	s.live = fmt.Sprintf("rt-%d", s.n)
	return map[string]any{"provider": provider, "accessToken": fmt.Sprintf("at-%d", s.n), "refreshToken": s.live,
		"expiresAt": time.Now().Add(s.lasts).UTC().Format(time.RFC3339), "accountId": "acct-1", "accountEmail": "ada@example.com"}
}

func (s *fakeSubs) serve(what, provider, state string, given json.RawMessage) (int, any) {
	refused := func(code int, why string) (int, any) {
		return code, map[string]any{"error": why, "code": why}
	}
	if s == nil {
		if what == "providers" {
			return http.StatusOK, map[string]any{"providers": []any{}}
		}
		return http.StatusNotImplemented, map[string]any{"error": "this worker was built without subscriptions", "code": "unavailable"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked[what]++
	// with is an answer with what the subscription serves, where that is listed.
	with := func(out map[string]any) map[string]any {
		if models := []string{subAstra, subSol}; !s.unlisted {
			if s.serves != nil {
				models = s.serves
			}
			out["models"] = models
		}
		return out
	}
	switch what {
	case "providers":
		// As the SDK lists them: one signed in to in a browser and one given a key are not ones a hire uses.
		return http.StatusOK, map[string]any{"providers": []map[string]any{
			{"id": subChatGPT, "name": "ChatGPT", "authorization": "device_code", "usage": true},
			{"id": "anthropic_claude_code", "name": "Claude Code", "authorization": "authorization_code"},
			{"id": "xai_grok", "name": "Grok", "authorization": "device_code"},
			{"id": "vercel_token_pass", "name": "Vercel Token Pass", "authorization": "api_key"},
		}}
	case "authorize":
		s.approved, s.declined = false, false
		s.state = "state-" + provider + "-first"
		return http.StatusOK, map[string]any{"state": s.state, "authorization": map[string]any{"type": "device_code",
			"url": "https://auth.example.com/device", "code": "WXYZ-1234", "interval": 1, "expiresAt": time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339)}}
	case "complete":
		switch {
		case state != s.state:
			return refused(http.StatusBadRequest, "invalid_authorization")
		case s.declined:
			return refused(http.StatusForbidden, "authorization_denied")
		case !s.approved:
			out := map[string]any{"status": "pending", "retry_after": 1}
			if next, ok := strings.CutSuffix(s.state, "-first"); ok {
				s.state = next + "-second"
				out["state"] = s.state
			}
			return http.StatusOK, out
		}
		s.state = ""
		return http.StatusOK, with(map[string]any{"status": "connected", "credentials": s.give(strings.Split(state, "-")[1])})
	case "usage":
		var had struct{ AccessToken string }
		_ = json.Unmarshal(given, &had)
		if had.AccessToken == "" {
			return refused(http.StatusUnauthorized, "invalid_credentials")
		}
		return http.StatusOK, map[string]any{"windows": []map[string]any{{"minutes": 300, "utilization": .42, "resets_at": time.Now().Add(time.Hour)}}}
	case "refresh":
		var had struct{ Provider, RefreshToken string }
		_ = json.Unmarshal(given, &had)
		switch {
		case s.down > 0:
			s.down--
			return refused(http.StatusBadGateway, "provider_error")
		case had.RefreshToken == "" || had.RefreshToken != s.live:
			return refused(http.StatusUnauthorized, "reauthorization_required")
		}
		return http.StatusOK, with(map[string]any{"credentials": s.give(had.Provider)})
	}
	return http.StatusNotFound, map[string]any{"error": "not found"}
}

// subsLab is the lab on a server whose worker signs people in to their subscriptions, with Ada's personal hire
// ops on an Anthropic key.
func subsLab(t *testing.T) (lab, *fakeSubs, *fakeWorker) {
	t.Helper()
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	w.subs = newFakeSubs()
	l := newLab(t, agents)
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("Ada making ops: %d", code)
	}
	return l, w.subs, w
}

// say is Ada messaging ops.
func say(t *testing.T, l lab, text string) {
	t.Helper()
	if code := l.ada.call("POST", "agents/ops/messages?org=lab", true, map[string]string{"text": text}, nil); code != http.StatusAccepted {
		t.Fatalf("messaging ops: %d", code)
	}
}

// failedWith waits for ops's last message to have failed for want.
func failedWith(t *testing.T, l lab, want string) {
	t.Helper()
	waitFor(t, "ops to say "+want, func() bool { return strings.Contains(consoleAgents(t, l.ada)["ops"].Failed, want) })
}

// signIn is b signing in to ChatGPT from the console: they start, type the code at the provider, and the
// console asks until it is done.
func signIn(t *testing.T, b *browser, s *fakeSubs) { t.Helper(); signInTo(t, b, s, subChatGPT) }

func signInTo(t *testing.T, b *browser, s *fakeSubs, kind string) {
	t.Helper()
	var start hireapi.SubConnect
	if code := b.call("POST", "agent-credentials/subscriptions/"+kind+"?org=lab", true, nil, &start); code != http.StatusOK {
		t.Fatalf("starting a sign-in: %d", code)
	}
	s.set(func(s *fakeSubs) { s.approved = true })
	var done hireapi.SubFinished
	if code := b.call("POST", "agent-credentials/subscriptions/"+kind+"/finish?org=lab", true, map[string]string{"attempt": start.Attempt}, &done); code != http.StatusOK || done.Status != "connected" {
		t.Fatalf("finishing a sign-in: %d %+v", code, done)
	}
}

// givenKey is what the worker was given as the key of its n'th message: for a subscription, what its provider gave.
func givenKey(t *testing.T, w *fakeWorker, n int) (workerModel, string) {
	t.Helper()
	waitFor(t, fmt.Sprintf("message %d to reach the worker", n+1), func() bool { return len(w.given()) > n })
	turn := w.given()[n]
	var key struct{ AccessToken string }
	if err := json.Unmarshal([]byte(turn.Key), &key); err != nil {
		t.Fatalf("the key the worker was given is not a sign-in: %q", turn.Key)
	}
	return turn.Model, key.AccessToken
}

func TestSubscriptionRequiresExplicitSelectionByItsPayer(t *testing.T) {
	l, s, w := subsLab(t)

	// The server takes the kinds a person signs in to with a code, and the Model tab offers them.
	has := credentials(t, l.ada, "")
	if got := has.Subscriptions; len(got) != 2 || got[0] != (hireapi.SubKind{ID: subChatGPT, Name: "ChatGPT", Usage: true}) || got[1].ID != "xai_grok" {
		t.Fatalf("the subscriptions a person can connect: %+v", got)
	}
	if code := l.ada.call("POST", "agent-credentials/subscriptions/anthropic_claude_code?org=lab", true, nil, nil); code != http.StatusBadRequest {
		t.Fatalf("signing in to a plan no hire can use: %d, want 400", code)
	}

	// Ada starts: she is shown where to go and the code, and never the half the provider is asked with.
	var start hireapi.SubConnect
	var raw json.RawMessage
	l.ada.call("POST", "agent-credentials/subscriptions/"+subChatGPT+"?org=lab", true, nil, &raw)
	if err := json.Unmarshal(raw, &start); err != nil || start.URL != "https://auth.example.com/device" || start.Code != "WXYZ-1234" || start.Name != "ChatGPT" || start.Interval != 1 {
		t.Fatalf("what Ada is shown: %s", raw)
	}
	if strings.Contains(string(raw), "state-") || strings.Contains(agentsState(t, l), "state-") {
		t.Fatal("the sign-in's state is shown, or stored in the clear")
	}
	// Until she approves it is pending, through the provider changing what it is asked with.
	finish := func(b *browser) (int, hireapi.SubFinished) {
		var out hireapi.SubFinished
		return b.call("POST", "agent-credentials/subscriptions/"+subChatGPT+"/finish?org=lab", true, map[string]string{"attempt": start.Attempt}, &out), out
	}
	for range 2 {
		if code, out := finish(l.ada); code != http.StatusOK || out.Status != "pending" || out.RetryAfter != 1 {
			t.Fatalf("before Ada approves: %d %+v", code, out)
		}
	}
	// Nobody else finishes it.
	s.set(func(s *fakeSubs) { s.approved = true })
	if code, _ := finish(l.bob); code != http.StatusGone {
		t.Fatalf("Bob finishing Ada's sign-in: %d, want 410", code)
	}
	if code, out := finish(l.ada); code != http.StatusOK || out.Status != "connected" || out.Account != "ada@example.com" || out.Name != "ChatGPT" {
		t.Fatalf("once Ada approved: %d %+v", code, out)
	}
	if code, _ := finish(l.ada); code != http.StatusGone {
		t.Fatalf("finishing it twice: %d, want 410", code)
	}
	if saved := agentsState(t, l); strings.Contains(saved, "at-1") || strings.Contains(saved, "rt-1") {
		t.Fatal("what the provider gave is stored in the clear")
	}

	// It is hers alone, listed with its account and what it serves.
	mine := credentials(t, l.ada, "")
	got := item(*mine.Mine, subChatGPT)
	if !got.Subscription || got.Name != "ChatGPT" || got.Account != "ada@example.com" || got.Model != subAstra || len(got.Models) != 2 || got.Models[1].ID != subSol || got.Reconnect != "" {
		t.Fatalf("Ada's subscription: %+v", got)
	}
	if theirs := credentials(t, l.bob, ""); len(*theirs.Mine) != 0 || len(theirs.Org) != 0 {
		t.Fatalf("Bob's credentials: %+v, want none", theirs)
	}
	if code := l.bob.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "bobs", Model: hireapi.Model{Provider: subChatGPT}}, nil); code != http.StatusBadRequest {
		t.Fatalf("Bob making an agent on a subscription he has not connected: %d, want 400", code)
	}

	if code := l.ada.call("POST", "agent-credentials/subscriptions/"+subChatGPT+"?org=lab", true, map[string]bool{"org": true}, nil); code != 400 {
		t.Fatalf("org sign-in: %d", code)
	}
	for _, in := range []hireapi.Settings{{Name: "team"}, {Name: "team", KeySaved: true}} {
		if code := l.ada.call("POST", "agents?org=lab", true, in, nil); code != 400 {
			t.Fatalf("implicit subscription selection: %d", code)
		}
	}
	// Only explicitly naming the provider selects her subscription; no copy is stored.
	for _, in := range []hireapi.Settings{{Name: "scout", Model: hireapi.Model{Provider: subChatGPT}}, {Name: "adas", Model: hireapi.Model{Provider: subChatGPT}}} {
		var made consoleAgent
		if code := l.ada.call("POST", "agents?org=lab", true, in, &made); code != http.StatusCreated {
			t.Fatalf("Ada making %s: %d", in.Name, code)
		}
		if made.Model != (hireapi.Model{Provider: subChatGPT, Model: subAstra}) || !made.OwnKey || made.KeyFrom != "Ada Lovelace" {
			t.Fatalf("%s: %+v own=%v from %q, want Ada's subscription", in.Name, made.Model, made.OwnKey, made.KeyFrom)
		}
	}
	// Nothing was spent on the plan to make them.
	if n := s.count("refresh"); n != 0 {
		t.Fatalf("the provider was asked to renew %d times before any message", n)
	}

	// One with a key of its own is moved onto it, on a model it serves and no other.
	edit := func(in hireapi.Settings) int { return l.ada.call("PUT", "agents/ops?org=lab", true, in, nil) }
	if code := edit(opsPlan(t, l, subSol)); code != http.StatusOK {
		t.Fatalf("Ada putting ops on her subscription: %d", code)
	}
	for why, in := range map[string]hireapi.Settings{
		"a model it does not serve": {Name: "ops", Model: hireapi.Model{Model: "openai/gpt-0"}},
		"a key for a subscription":  {Name: "ops", Key: "sk-right", Model: hireapi.Model{Provider: subChatGPT}},
		"an endpoint":               {Name: "ops", Model: hireapi.Model{Provider: subChatGPT, BaseURL: "https://example.com/v1"}},
	} {
		if code := edit(in); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", why, code)
		}
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model != (hireapi.Model{Provider: subChatGPT, Model: subSol}) || ops.KeyFrom != "Ada Lovelace" {
		t.Fatalf("ops: %+v from %q", ops.Model, ops.KeyFrom)
	}
	if used := item(*credentials(t, l.ada, "").Mine, subChatGPT).UsedBy; !slices.Equal(used, []string{"adas", "ops", "scout"}) {
		t.Fatalf("the agents on Ada's subscription: %v", used)
	}

	// A message goes to the worker with what the provider gave, for the model chosen and nothing else.
	say(t, l, "what shipped today?")
	if model, token := givenKey(t, w, 0); model != (workerModel{Provider: "subscription", Model: subSol}) || token != "at-1" {
		t.Fatalf("the worker was given %+v with %q", model, token)
	}
	// The Model tab offers her subscription's models, and Bob, who has none, a kind with nothing to choose yet.
	offered := func(b *browser) []string {
		var page struct {
			Providers []struct {
				ID     string
				Sub    bool
				Models []struct{ ID string }
			}
		}
		b.call("GET", "agents?org=lab", true, nil, &page)
		out := []string{}
		for _, p := range page.Providers {
			if p.ID == subChatGPT && p.Sub {
				for _, m := range p.Models {
					out = append(out, m.ID)
				}
			}
		}
		return out
	}
	if a, b := offered(l.ada), offered(l.bob); !slices.Equal(a, []string{subAstra, subSol}) || len(b) != 0 {
		t.Fatalf("the models offered: Ada %v, Bob %v", a, b)
	}
}

func TestASignInIsRenewedBeforeItRunsOutAndSaysWhenItHasEnded(t *testing.T) {
	l, s, w := subsLab(t)
	// What the provider gives lasts less than a message may run.
	s.set(func(s *fakeSubs) { s.lasts = 10 * time.Minute })
	signIn(t, l.ada, s)
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, opsPlan(t, l, ""), nil); code != http.StatusOK {
		t.Fatalf("Ada putting ops on her subscription: %d", code)
	}

	// It is renewed before the message, and the new one is what is kept.
	s.set(func(s *fakeSubs) { s.lasts = 10 * 24 * time.Hour })
	say(t, l, "one")
	if _, token := givenKey(t, w, 0); token != "at-2" {
		t.Fatalf("the first message went with %q, want the renewed sign-in", token)
	}
	say(t, l, "two")
	if _, token := givenKey(t, w, 1); token != "at-2" || s.count("refresh") != 1 {
		t.Fatalf("the second message went with %q after %d renewals, want the one kept", token, s.count("refresh"))
	}
	if saved := agentsState(t, l); strings.Contains(saved, "at-2") || strings.Contains(saved, "rt-2") {
		t.Fatal("a renewed sign-in is stored in the clear")
	}

	// A provider that is not answering does not end a sign-in that still lasts.
	s.set(func(s *fakeSubs) { s.lasts, s.down = 10*time.Minute, 1 })
	signIn(t, l.ada, s)
	say(t, l, "three")
	if _, token := givenKey(t, w, 2); token != "at-3" {
		t.Fatalf("the message went with %q, want the sign-in as it is", token)
	}

	// The provider ends it: the agent says so, the credential shows it, and nothing new is put on it.
	s.set(func(s *fakeSubs) { s.live = "" })
	say(t, l, "four")
	failedWith(t, l, "ChatGPT sign-in ended: sign in again")
	if got := item(*credentials(t, l.ada, "").Mine, subChatGPT); got.Reconnect != "sign_in" {
		t.Fatalf("Ada's subscription once ended: %+v", got)
	}
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "late"}, nil); code != http.StatusBadRequest {
		t.Fatalf("Ada making an agent on an ended sign-in: %d, want 400", code)
	}

	// Signing in again serves every agent that was on it, with nothing done to them.
	s.set(func(s *fakeSubs) { s.lasts = 10 * 24 * time.Hour })
	signIn(t, l.ada, s)
	say(t, l, "five")
	waitFor(t, "ops to answer on the new sign-in", func() bool {
		given := w.given()
		return strings.Contains(given[len(given)-1].Key, "at-4") && strings.Contains(given[len(given)-1].Text, "five")
	})
	if got := item(*credentials(t, l.ada, "").Mine, subChatGPT); got.Reconnect != "" || !slices.Equal(got.UsedBy, []string{"ops"}) {
		t.Fatalf("Ada's subscription signed in again: %+v", got)
	}
}

func TestASubscriptionTakenAwayIsGoneAndASignInDeclinedChangesNothing(t *testing.T) {
	l, s, _ := subsLab(t)
	var started hireapi.SubConnect
	start := func() {
		l.ada.call("POST", "agent-credentials/subscriptions/"+subChatGPT+"?org=lab", true, nil, &started)
	}
	finish := func() (int, string) {
		var out struct{ Error struct{ Code string } }
		return l.ada.call("POST", "agent-credentials/subscriptions/"+subChatGPT+"/finish?org=lab", true, map[string]string{"attempt": started.Attempt}, &out), out.Error.Code
	}
	// Declined at the provider: nothing is kept, and the sign-in is over.
	start()
	s.set(func(s *fakeSubs) { s.declined = true })
	if code, why := finish(); code != http.StatusConflict || why != "denied" {
		t.Fatalf("a sign-in declined: %d %q, want denied", code, why)
	}
	if code, _ := finish(); code != http.StatusGone || len(*credentials(t, l.ada, "").Mine) != 0 {
		t.Fatalf("after it was declined: %d, with %+v saved", code, *credentials(t, l.ada, "").Mine)
	}

	signIn(t, l.ada, s)
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, opsPlan(t, l, ""), nil); code != http.StatusOK {
		t.Fatalf("Ada putting ops on what she saved: %d", code)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Provider != subChatGPT {
		t.Fatalf("ops is on %+v, want her subscription before any key", ops.Model)
	}
	// Taken away with a sign-in to it under way: it is gone, the agent says why, and the sign-in does not bring it back.
	start()
	if code := l.ada.call("DELETE", "agent-credentials/mine/"+subChatGPT+"?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada taking her subscription away: %d", code)
	}
	s.set(func(s *fakeSubs) { s.approved = true })
	if code, _ := finish(); code != http.StatusGone || len(*credentials(t, l.ada, "").Mine) != 0 {
		t.Fatalf("a sign-in finished after it was taken away: %d, with %+v saved", code, *credentials(t, l.ada, "").Mine)
	}
	say(t, l, "anyone there?")
	failedWith(t, l, "subscription, which is gone")
	if ops := consoleAgents(t, l.ada)["ops"]; ops.OwnKey {
		t.Fatal("ops is shown as having something to think with")
	}
}

func TestAWorkerBuiltWithoutSubscriptionsOffersNone(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	if has := credentials(t, l.ada, ""); len(has.Subscriptions) != 0 {
		t.Fatalf("credentials on a worker with no SDK: %+v", has)
	}
	if code := l.ada.call("POST", "agent-credentials/subscriptions/"+subChatGPT+"?org=lab", true, nil, nil); code != http.StatusBadRequest {
		t.Fatalf("signing in on a worker with no SDK: %d, want 400", code)
	}
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "scout", Model: hireapi.Model{Provider: subChatGPT}}, nil); code != http.StatusBadRequest {
		t.Fatalf("an agent on a subscription nobody can connect: %d, want 400", code)
	}
}

func TestAPersonSignsInFromTheirMachineAsTheyDoInTheConsole(t *testing.T) {
	l, s, _ := subsLab(t)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	ask := map[string]string{"kind": "xai_grok"}

	var has hireapi.Credentials
	if err := laptop.Post(ctx, "agents/credentials/list", struct{}{}, &has); err != nil || len(has.Subscriptions) != 2 {
		t.Fatalf("the subscriptions Ada's machine is told of: %+v %v", has.Subscriptions, err)
	}
	var start hireapi.SubConnect
	if err := laptop.Post(ctx, "agents/credentials/connect", ask, &start); err != nil || start.Code == "" || start.URL == "" || start.Kind != "xai_grok" {
		t.Fatalf("starting from a machine: %+v %v", start, err)
	}
	ask["attempt"] = start.Attempt
	var done hireapi.SubFinished
	if err := laptop.Post(ctx, "agents/credentials/connect/finish", ask, &done); err != nil || done.Status != "pending" {
		t.Fatalf("before Ada approves: %+v %v", done, err)
	}
	s.set(func(s *fakeSubs) { s.approved = true })
	if err := laptop.Post(ctx, "agents/credentials/connect/finish", ask, &done); err != nil || done.Status != "connected" || done.Account != "ada@example.com" {
		t.Fatalf("once Ada approved: %+v %v", done, err)
	}
	// It is the same credential the console shows, and hers: a hire she makes from the machine is on it.
	if got := item(*credentials(t, l.ada, "").Mine, "xai_grok"); !got.Subscription || got.Name != "Grok" {
		t.Fatalf("Ada's credentials in the console: %+v", got)
	}
	var made hireapi.Status
	if err := laptop.Post(ctx, "agents/create", hireapi.Settings{Name: "scout", Model: hireapi.Model{Provider: "xai_grok"}}, &made); err != nil || made.Model.Provider != "xai_grok" || made.KeyFrom != "Ada Lovelace" {
		t.Fatalf("a hire made from her machine: %+v %v", made, err)
	}
	// Bob's machine has none of it.
	bobbox := l.add(l.invite(l.bob), &fakeMachine{name: "bobbox"}, pool.AcceptOrg)
	var perr *pool.Error
	if err := bobbox.Post(ctx, "agents/credentials/connect/finish", ask, &done); !errors.As(err, &perr) || perr.Code != "expired" {
		t.Fatalf("Bob's machine finishing a sign-in he did not start: %v", err)
	}
	if err := bobbox.Post(ctx, "agents/credentials/list", struct{}{}, &has); err != nil || len(*has.Mine) != 0 {
		t.Fatalf("Bob's credentials: %+v %v", has.Mine, err)
	}
}

func TestARenewalFollowsWhatThePlanServesAndIsKeptWhenThatCannotBeListed(t *testing.T) {
	l, s, w := subsLab(t)
	s.set(func(s *fakeSubs) { s.lasts = 10 * time.Minute })
	signIn(t, l.ada, s)
	onSub := opsPlan(t, l, subSol)
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, onSub, nil); code != http.StatusOK {
		t.Fatalf("Ada putting ops on her subscription: %d", code)
	}

	// Renewed with nothing said of what it serves: the new sign-in is kept, and it serves what it did.
	s.set(func(s *fakeSubs) { s.unlisted = true })
	say(t, l, "one")
	if _, token := givenKey(t, w, 0); token != "at-2" {
		t.Fatalf("the message went with %q, want the renewed sign-in", token)
	}
	if got := item(*credentials(t, l.ada, "").Mine, subChatGPT); len(got.Models) != 2 || got.Model != subAstra {
		t.Fatalf("Ada's subscription after a renewal with no list: %+v", got)
	}

	// Renewed onto a plan that dropped the model new hires start on: they start on one it serves.
	s.set(func(s *fakeSubs) { s.unlisted, s.serves = false, []string{subSol} })
	say(t, l, "two")
	if _, token := givenKey(t, w, 1); token != "at-3" {
		t.Fatalf("the message went with %q, want the sign-in renewed again", token)
	}
	if got := item(*credentials(t, l.ada, "").Mine, subChatGPT); len(got.Models) != 1 || got.Model != subSol {
		t.Fatalf("Ada's subscription once the plan dropped a model: %+v", got)
	}
	var made consoleAgent
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "scout", Model: hireapi.Model{Provider: subChatGPT}}, &made); code != http.StatusCreated || made.Model.Model != subSol {
		t.Fatalf("a hire made with no model named: %d %+v", code, made.Model)
	}

	// Renewed onto a plan that says it serves nothing: that is believed, and the agent says so.
	s.set(func(s *fakeSubs) { s.serves = []string{} })
	say(t, l, "three")
	failedWith(t, l, "subscription does not serve")
	if got := item(*credentials(t, l.ada, "").Mine, subChatGPT); len(got.Models) != 0 || got.Model != "" {
		t.Fatalf("Ada's subscription once the plan serves nothing: %+v", got)
	}

	// Signed in to with nothing listed: the sign-in is kept, serves nothing, and no hire is put on it unasked.
	s.set(func(s *fakeSubs) { s.unlisted, s.lasts = true, 10*24*time.Hour })
	l.ada.call("DELETE", "agent-credentials/mine/"+subChatGPT+"?org=lab", true, nil, nil)
	signIn(t, l.ada, s)
	if got := item(*credentials(t, l.ada, "").Mine, subChatGPT); !got.Subscription || len(got.Models) != 0 || got.Reconnect != "" {
		t.Fatalf("a subscription signed in to with nothing listed: %+v", got)
	}
	if code := l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "late"}, nil); code != http.StatusBadRequest {
		t.Fatalf("a hire made on a subscription that serves nothing: %d, want 400", code)
	}
}

func opsPlan(t *testing.T, l lab, model string) hireapi.Settings {
	t.Helper()
	return hireapi.Settings{Name: "ops", UsePlan: consoleAgents(t, l.ada)["ops"].Agent, PlanAt: item(*credentials(t, l.ada, "").Mine, subChatGPT).At, Model: hireapi.Model{Provider: subChatGPT, Model: model}}
}

func TestSharedHireCannotReuseLegacySignIn(t *testing.T) {
	l, s, w := subsLab(t)
	signIn(t, l.ada, s)
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, opsPlan(t, l, ""), nil); code != 200 {
		t.Fatal(code)
	}
	changeAgentsState(t, l, func(st map[string]any) { delete(st["agents"].(map[string]any)["ops"].(map[string]any), "permissions") })
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: subChatGPT, Model: subSol}}, nil); code != 400 {
		t.Fatalf("legacy edit: %d", code)
	}
	say(t, l, "test")
	failedWith(t, l, "subscription requires payer control")
	if len(w.given()) != 0 || s.count("refresh") != 0 {
		t.Fatal("legacy shared plan reached worker")
	}
}

func TestLegacyHirePlanSwitch(t *testing.T) {
	for _, personal := range []bool{false, true} {
		t.Run(fmt.Sprintf("personal=%v", personal), func(t *testing.T) {
			l, s, w := subsLab(t)
			signIn(t, l.ada, s)
			changeAgentsState(t, l, func(st map[string]any) {
				a := st["agents"].(map[string]any)["ops"].(map[string]any)
				delete(a, "permissions")
				a["personal"] = personal
				a["machines"] = []string{"desk"}
			})
			before := consoleAgents(t, l.ada)["ops"]
			plan := opsPlan(t, l, subSol)
			edit := func(b *browser, in hireapi.Settings, want int) {
				t.Helper()
				if code := b.call("PUT", "agents/ops?org=lab", true, in, nil); code != want {
					t.Fatalf("edit: %d want %d", code, want)
				}
			}
			edit(l.bob, plan, 403)
			invalid := plan
			invalid.UsePlan = ""
			edit(l.ada, invalid, 400)
			invalid = plan
			invalid.PlanAt = plan.PlanAt.Add(time.Second)
			edit(l.ada, invalid, 400)
			edit(l.ada, plan, 200)
			edit(l.ada, hireapi.Settings{Model: hireapi.Model{Model: subAstra}}, 400)
			check := func() consoleAgent {
				a := consoleAgents(t, l.ada)["ops"]
				if a.Agent != before.Agent || a.Permissions != before.Permissions || !slices.Equal(a.Machines, before.Machines) || a.People != before.People {
					t.Fatal("changed identity or permissions")
				}
				return a
			}
			if a := check(); !a.OwnKey || a.KeyFrom != "Ada Lovelace" || a.Model != plan.Model {
				t.Fatal("wrong subscription")
			}
			w.stall, w.stalled, w.resume = true, make(chan struct{}), make(chan struct{})
			say(t, l, "stall once")
			select {
			case <-w.stalled:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not start")
			}
			back := hireapi.Settings{Key: "sk-ant-right"}
			func() {
				defer close(w.resume)
				say(t, l, "queued")
				edit(l.ada, back, 409)
			}()
			if _, token := givenKey(t, w, 0); token != "at-1" {
				t.Fatal("wrong payer")
			}
			waitFor(t, "turn to finish", func() bool { return check().Waiting == 0 })
			if !personal {
				signIn(t, l.ada, s)
				if check().OwnKey {
					t.Fatal("reconnected without consent")
				}
				edit(l.ada, plan, 400)
				edit(l.ada, opsPlan(t, l, subSol), 200)
			}
			edit(l.ada, back, 200)
			if a := check(); !a.OwnKey || a.KeyFrom != "" || a.Provider == subChatGPT {
				t.Fatal("not back on key")
			}
		})
	}
}

func TestNamedSubscriptionsStayPrivateAndPinConsentToTheirSignIn(t *testing.T) {
	l, s, w := subsLab(t)
	const account = "agent-credentials/mine/"
	const org = "?org=lab"
	const sign = "agent-credentials/subscriptions/" + subChatGPT
	start := func(body map[string]any) hireapi.SubConnect {
		t.Helper()
		var out hireapi.SubConnect
		if code := l.ada.call("POST", sign+org, true, body, &out); code != http.StatusOK || out.Attempt == "" {
			t.Fatalf("starting account sign-in: %d", code)
		}
		return out
	}
	finish := func(b *browser, a hireapi.SubConnect) int {
		return b.call("POST", sign+"/finish"+org, true, map[string]string{"attempt": a.Attempt}, nil)
	}
	connect := func(label string) {
		a := start(map[string]any{"add": true, "label": label})
		s.set(func(s *fakeSubs) { s.approved = true })
		if finish(l.ada, a) != http.StatusOK {
			t.Fatal("could not connect named account")
		}
	}
	stale := start(map[string]any{"add": true, "label": "Abandoned"})
	a := start(map[string]any{"add": true, "label": "First"})
	if finish(l.ada, stale) != http.StatusGone || finish(l.bob, a) != http.StatusGone || s.count("complete") != 0 {
		t.Fatal("a stale or peer attempt reached the provider")
	}
	s.set(func(s *fakeSubs) { s.approved = true })
	if finish(l.ada, a) != http.StatusOK {
		t.Fatal("current attempt did not complete")
	}
	connect("Second")
	mine := *credentials(t, l.ada, "").Mine
	if len(mine) != 2 || len(*credentials(t, l.bob, "").Mine) != 0 {
		t.Fatalf("unexpected private inventory: %+v", mine)
	}
	second := mine[slices.IndexFunc(mine, func(i hireapi.SavedItem) bool { return i.Label == "Second" })]
	path := account + second.ID
	var usage struct {
		Windows []struct {
			Minutes     int
			Utilization float64
		}
	}
	if code := l.bob.call("POST", path+"/usage"+org, true, nil, nil); code != http.StatusNotFound || s.count("usage") != 0 {
		t.Fatalf("peer usage: %d", code)
	}
	if code := l.ada.call("POST", path+"/usage"+org, true, nil, &usage); code != http.StatusOK || len(usage.Windows) != 1 || usage.Windows[0].Utilization != .42 {
		t.Fatalf("own usage: %d %+v", code, usage)
	}
	if code := l.bob.call("DELETE", path+org, true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("peer disconnect: %d", code)
	}
	ops := consoleAgents(t, l.ada)["ops"]
	edit := hireapi.Settings{Model: hireapi.Model{Provider: subChatGPT, Model: subAstra, Credential: second.ID}, UsePlan: ops.Agent, PlanAt: second.At}
	if code := l.ada.call("PUT", "agents/ops"+org, true, edit, nil); code != http.StatusOK {
		t.Fatalf("selecting named account: %d", code)
	}
	say(t, l, "on the second account")
	if _, token := givenKey(t, w, 0); token != "at-2" {
		t.Fatal("wrong account used")
	}
	scout := hireapi.Settings{Name: "scout", Model: edit.Model, PlanAt: second.At}
	if code := l.ada.call("POST", "agents"+org, true, scout, nil); code != http.StatusCreated {
		t.Fatalf("creating a personal hire on the named plan: %d", code)
	}
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "plan-laptop"}, pool.AcceptOrg)
	fromCLI := hireapi.Settings{Name: scout.Name, Model: hireapi.Model{Provider: subChatGPT, Model: subSol}}
	var changed hireapi.Status
	if err := laptop.Post(t.Context(), "agents/edit", fromCLI, &changed); err != nil || changed.Model.Credential != second.ID || changed.Model.Model != subSol {
		t.Fatalf("editing the model without changing the payer: %+v %v", changed.Model, err)
	}
	again := start(map[string]any{"slot": second.ID})
	s.set(func(s *fakeSubs) { s.approved = true })
	if finish(l.ada, again) != http.StatusOK {
		t.Fatal("reconnect failed")
	}
	fromCLI.Model.Model = subAstra
	if err := laptop.Post(t.Context(), "agents/edit", fromCLI, nil); err == nil || !strings.Contains(err.Error(), "sign-in changed") {
		t.Fatalf("an old consent was reused after reconnect: %v", err)
	}
	say(t, l, "do not infer new consent")
	failedWith(t, l, "sign-in changed")
	if code := l.ada.call("PUT", "agents/ops"+org, true, edit, nil); code != http.StatusBadRequest {
		t.Fatalf("stale selection consent: %d", code)
	}
	// Disconnect invalidates an in-flight attempt, not just the installed token.
	pending := start(map[string]any{"slot": second.ID})
	if code := l.ada.call("DELETE", path+org, true, nil, nil); code != http.StatusOK {
		t.Fatalf("disconnect: %d", code)
	}
	s.set(func(s *fakeSubs) { s.approved = true })
	if finish(l.ada, pending) != http.StatusGone || len(*credentials(t, l.ada, "").Mine) != 1 {
		t.Fatal("disconnect revived an account or removed the other account")
	}
}
