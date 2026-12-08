package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/devin"
)

// fakeDevin is Devin's v3 session API as its OpenAPI spec describes it, for one org. Each message a user sends
// gets an answer from Devin, and the session waits for the user again.
type fakeDevin struct {
	mu       sync.Mutex
	sessions map[string]map[string]any
	messages map[string][]map[string]any
	auth     []string
	n        int
}

func newFakeDevin(t *testing.T) (*fakeDevin, *httptest.Server) {
	f := &fakeDevin{sessions: map[string]map[string]any{}, messages: map[string][]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeDevin) say(id, source, text string) {
	f.n++
	f.messages[id] = append(f.messages[id], map[string]any{"event_id": fmt.Sprintf("e%d", f.n), "source": source, "message": text, "created_at": time.Now().Unix()})
}

func (f *fakeDevin) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	path, ok := strings.CutPrefix(r.URL.Path, "/v3/organizations/org-test/sessions")
	if !ok {
		http.Error(w, `{"detail":"not found"}`, http.StatusNotFound)
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.Method == http.MethodPost && path == "":
		id := fmt.Sprintf("devin-%d", len(f.sessions)+1)
		now := time.Now().Unix()
		s := map[string]any{"session_id": id, "url": "https://app.devin.ai/sessions/" + id, "status": "running", "status_detail": "waiting_for_user",
			"title": body["title"], "tags": body["tags"], "org_id": "org-test", "created_at": now, "updated_at": now, "acus_consumed": 0, "pull_requests": []any{}}
		f.sessions[id] = s
		f.say(id, "user", body["prompt"].(string))
		f.say(id, "devin", "on it")
		reply(s)
	case r.Method == http.MethodGet && path == "":
		reply(map[string]any{"items": []any{}, "has_next_page": false})
	case len(parts) == 1 && f.sessions[parts[0]] == nil:
		http.Error(w, `{"detail":"Session not found"}`, http.StatusNotFound)
	case r.Method == http.MethodGet && len(parts) == 1:
		reply(f.sessions[parts[0]])
	case r.Method == http.MethodDelete && len(parts) == 1:
		f.sessions[parts[0]]["status"] = "exit"
		reply(f.sessions[parts[0]])
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "messages":
		all := f.messages[parts[0]]
		// One message a page, so reading a transcript follows the cursor.
		start := 0
		if after := r.URL.Query().Get("after"); after != "" {
			fmt.Sscanf(after, "%d", &start)
		}
		page := map[string]any{"items": all[start:min(start+1, len(all))], "has_next_page": start+1 < len(all), "end_cursor": fmt.Sprint(start + 1)}
		reply(page)
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "messages":
		f.say(parts[0], "user", body["message"].(string))
		f.say(parts[0], "devin", "done: "+body["message"].(string))
		reply(f.sessions[parts[0]])
	default:
		http.Error(w, `{"detail":"not found"}`, http.StatusNotFound)
	}
}

func devinEnv(t *testing.T, url string) func() (*Env, error) {
	home := t.TempDir()
	vars := map[string]string{"CONTEXT_DROP_HOME": home, "DEVIN_API_KEY": "cog_secret", "DEVIN_ORG_ID": "org-test", "DEVIN_API_URL": url}
	return func() (*Env, error) { return &Env{Home: home, Getenv: func(k string) string { return vars[k] }}, nil }
}

// A Devin session is started, listed, read, messaged with a reply waited for, and stopped, through the same
// calls as every other agent.
func TestDevinSessionLifecycle(t *testing.T) {
	f, srv := newFakeDevin(t)
	newEnv := devinEnv(t, srv.URL)
	ctx := context.Background()
	providers := []Provider{devinProvider{}}

	res, err := Launch(ctx, newEnv, providers, LaunchOptions{Kind: Devin, Name: "fix-ci", Prompt: "fix CI", Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Registered || res.Session.Agent != Devin || !strings.HasPrefix(res.Session.ID, "dv-") || res.Session.NativeID != "devin-1" {
		t.Fatalf("launch = %+v", res)
	}

	env, _ := newEnv()
	idx := Discover(ctx, env, providers)
	if len(idx.Warnings) > 0 || len(idx.Sessions) != 1 {
		t.Fatalf("discover = %+v", idx)
	}
	s := idx.Sessions[0]
	if s.ID != res.Session.ID || s.Name != "fix-ci" || s.Status != StatusIdle || s.Delivery != deliveryDevin {
		t.Fatalf("listed %+v", s)
	}
	if got, err := idx.Resolve("fix-ci"); err != nil || got.ID != s.ID {
		t.Fatalf("resolve by name = %v, %v", got.ID, err)
	}

	msgs, err := devinProvider{}.Transcript(ctx, env, s)
	if err != nil || len(msgs) != 2 || msgs[0].Role != "user" || msgs[0].Text != "fix CI" || msgs[1].Role != "assistant" {
		t.Fatalf("transcript = %+v, %v", msgs, err)
	}

	sent := "also add a test"
	if _, err := Send(ctx, env, providers, idx, s, sent, SendOptions{ReplyTo: "cc-1"}); err != nil {
		t.Fatal(err)
	}
	// Devin has no cdrop to answer with, so it is not told to use one.
	f.mu.Lock()
	got := f.messages["devin-1"][2]["message"].(string)
	f.mu.Unlock()
	if !strings.Contains(got, "cc-1") || strings.Contains(got, "cdrop send") {
		t.Fatalf("delivered %q", got)
	}
	fresh, _, err := WaitForReply(ctx, newEnv, providers, s, WaitOptions{Sent: sent, Timeout: 5 * time.Second, Interval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if last := fresh[len(fresh)-1]; last.Role != "assistant" || !strings.Contains(last.Text, sent) {
		t.Fatalf("reply = %+v", fresh)
	}

	if _, err := Stop(ctx, env, s, StopOptions{}); err != nil {
		t.Fatal(err)
	}
	if f.sessions["devin-1"]["status"] != "exit" {
		t.Fatalf("stop did not terminate: %v", f.sessions["devin-1"])
	}
	if idx := Discover(ctx, env, providers); len(idx.Sessions) != 0 {
		t.Fatalf("stopped session still listed: %+v", idx.Sessions)
	}
	for _, a := range f.auth {
		if a != "Bearer cog_secret" {
			t.Fatalf("request authorized with %q", a)
		}
	}
}

// A session that is gone from Devin is forgotten; one Devin ended is no longer listed.
func TestDevinDiscoverDropsEndedSessions(t *testing.T) {
	f, srv := newFakeDevin(t)
	newEnv := devinEnv(t, srv.URL)
	ctx := context.Background()
	env, _ := newEnv()
	for _, p := range []string{"a", "b"} {
		if _, err := launchDevin(ctx, env, LaunchOptions{Kind: Devin, Prompt: p}); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	delete(f.sessions, "devin-1")
	f.sessions["devin-2"]["status"] = "error"
	f.mu.Unlock()
	if got := Discover(ctx, env, []Provider{devinProvider{}}).Sessions; len(got) != 0 {
		t.Fatalf("listed %+v", got)
	}
	records, _ := env.devinRecords()
	if len(records) != 1 || records[0].ID != "devin-2" {
		t.Fatalf("records = %+v", records)
	}
}

func TestDevinStatus(t *testing.T) {
	for _, c := range []struct{ status, detail, want string }{
		{"running", "working", StatusWorking},
		{"running", "waiting_for_user", StatusIdle},
		{"running", "finished", StatusIdle},
		{"running", "waiting_for_approval", StatusBlocked},
		{"suspended", "inactivity", StatusIdle},
		{"new", "", StatusWorking},
		{"resuming", "", StatusWorking},
	} {
		if got := devinStatus(devin.Session{Status: c.status, StatusDetail: c.detail}); got != c.want {
			t.Errorf("%s/%s = %s, want %s", c.status, c.detail, got, c.want)
		}
	}
}

func TestDevinLaunchNeedsAPrompt(t *testing.T) {
	_, srv := newFakeDevin(t)
	_, err := Launch(context.Background(), devinEnv(t, srv.URL), []Provider{devinProvider{}}, LaunchOptions{Kind: Devin})
	if err == nil || !strings.Contains(err.Error(), "--prompt") {
		t.Fatalf("err = %v", err)
	}
}

type delivery struct{ to, from, text string }

func devinRelay(newEnv func() (*Env, error), got *[]delivery) *DevinRelay {
	return &DevinRelay{NewEnv: newEnv, Machine: "laptop", Deliver: func(_ context.Context, to, from, text string) error {
		*got = append(*got, delivery{to, from, text})
		return nil
	}}
}

// A session started for an agent has its answer carried back to that agent once its turn is done, and only
// once; a message the agent writes to it later has its answer carried back too.
func TestDevinRelayCarriesAnswersBack(t *testing.T) {
	f, srv := newFakeDevin(t)
	newEnv := devinEnv(t, srv.URL)
	ctx := context.Background()
	env, _ := newEnv()

	res, err := launchDevin(ctx, env, LaunchOptions{Kind: Devin, Name: "fix-ci", Prompt: "fix CI", ReplyTo: "laptop/pi-1234"})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	prompt := f.messages["devin-1"][0]["message"].(string)
	f.mu.Unlock()
	if !strings.Contains(prompt, "fix CI") || !strings.Contains(prompt, "started by the agent laptop/pi-1234") {
		t.Fatalf("Devin was given %q", prompt)
	}

	var got []delivery
	relay := devinRelay(newEnv, &got)
	// A session still working is not relayed.
	f.mu.Lock()
	f.sessions["devin-1"]["status_detail"] = "working"
	f.mu.Unlock()
	if err := relay.Pass(ctx); err != nil || len(got) != 0 {
		t.Fatalf("relayed while working: %v, %+v", err, got)
	}
	// Done: found done once, then again, which is when it goes.
	f.mu.Lock()
	f.sessions["devin-1"]["status_detail"] = "waiting_for_user"
	f.mu.Unlock()
	if err := relay.Pass(ctx); err != nil || len(got) != 0 {
		t.Fatalf("relayed on the first sight of done: %v, %+v", err, got)
	}
	if err := relay.Pass(ctx); err != nil || len(got) != 1 {
		t.Fatalf("pass = %v, deliveries %+v", err, got)
	}
	d := got[0]
	if d.to != "laptop/pi-1234" || d.from != "Devin session "+res.Session.ID || !strings.Contains(d.text, "on it") ||
		!strings.Contains(d.text, "cdrop send laptop/"+res.Session.ID) || !strings.Contains(d.text, "https://app.devin.ai/sessions/devin-1") {
		t.Fatalf("delivered %+v", d)
	}
	if err := relay.Pass(ctx); err != nil || len(got) != 1 {
		t.Fatalf("answered twice: %+v", got)
	}

	// An agent writes to it: its answer is carried back to that agent.
	idx := Discover(ctx, env, []Provider{devinProvider{}})
	if _, err := Send(ctx, env, []Provider{devinProvider{}}, idx, idx.Sessions[0], "also add a test", SendOptions{ReplyTo: "cc-9999"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := relay.Pass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || got[1].to != "cc-9999" || !strings.Contains(got[1].text, "done: ") || strings.Contains(got[1].text, "on it") {
		t.Fatalf("second answer = %+v", got)
	}
}

// Nothing is awaited, so nothing is read: no Devin call is made for a session no one asked for.
func TestDevinRelayLeavesUnaskedSessionsAlone(t *testing.T) {
	f, srv := newFakeDevin(t)
	newEnv := devinEnv(t, srv.URL)
	env, _ := newEnv()
	if _, err := launchDevin(context.Background(), env, LaunchOptions{Kind: Devin, Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	before := len(f.auth)
	f.mu.Unlock()
	var got []delivery
	if err := devinRelay(newEnv, &got).Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(got) != 0 || len(f.auth) != before {
		t.Fatalf("read Devin for a session no one awaits: %d calls, %+v", len(f.auth)-before, got)
	}
}

// An answer that could not be delivered is tried again.
func TestDevinRelayRetriesFailedDelivery(t *testing.T) {
	f, srv := newFakeDevin(t)
	newEnv := devinEnv(t, srv.URL)
	env, _ := newEnv()
	if _, err := launchDevin(context.Background(), env, LaunchOptions{Kind: Devin, Prompt: "x", ReplyTo: "cc-1"}); err != nil {
		t.Fatal(err)
	}
	_ = f
	fail, sent := true, 0
	relay := &DevinRelay{NewEnv: newEnv, Deliver: func(context.Context, string, string, string) error {
		if fail {
			return fmt.Errorf("agent is not live")
		}
		sent++
		return nil
	}}
	relay.Pass(context.Background())
	if err := relay.Pass(context.Background()); err == nil {
		t.Fatal("a failed delivery was not reported")
	}
	fail = false
	if err := relay.Pass(context.Background()); err != nil || sent != 1 {
		t.Fatalf("retry = %v, sent %d", err, sent)
	}
}
