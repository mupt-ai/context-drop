package agents

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/devin"
	"contextdrop.dev/context-drop/internal/devin/devintest"
)

// TestMain lets the test binary stand in for `devin acp --cloud` (devintest.NewACP).
func TestMain(m *testing.M) {
	if devintest.ServeACPIfAsked() {
		return
	}
	os.Exit(m.Run())
}

func devinEnv(t *testing.T, api *devintest.API) func() (*Env, error) {
	home := t.TempDir()
	vars := api.Env()
	vars["CONTEXT_DROP_HOME"] = home
	return func() (*Env, error) { return &Env{Home: home, Getenv: func(k string) string { return vars[k] }}, nil }
}

// A Devin session is started, listed, read, messaged with a reply waited for, and stopped, through the same
// calls as every other agent.
func TestDevinSessionLifecycle(t *testing.T) {
	api := devintest.NewAPI(t)
	newEnv := devinEnv(t, api)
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
	got := api.Said("devin-1")[2]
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
	if status, _ := api.Status("devin-1"); status != "exit" {
		t.Fatalf("stop left the session %s", status)
	}
	if idx := Discover(ctx, env, providers); len(idx.Sessions) != 0 {
		t.Fatalf("stopped session still listed: %+v", idx.Sessions)
	}
	for _, a := range api.Auth() {
		if a != "Bearer cog_secret" {
			t.Fatalf("request authorized with %q", a)
		}
	}
}

// A session that is gone from Devin is forgotten, unless it is new enough that Devin may not list it yet;
// one Devin ended is no longer listed.
func TestDevinDiscoverDropsEndedSessions(t *testing.T) {
	api := devintest.NewAPI(t)
	newEnv := devinEnv(t, api)
	ctx := context.Background()
	env, _ := newEnv()
	for _, p := range []string{"a", "b", "c"} {
		if _, err := launchDevin(ctx, env, LaunchOptions{Kind: Devin, Prompt: p}); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.updateDevin("devin-1", func(r *devinRecord) { r.Started = time.Now().Add(-time.Hour) }); err != nil {
		t.Fatal(err)
	}
	api.Forget("devin-1")
	api.SetStatus("devin-2", "error", "")
	api.Forget("devin-3")
	got := Discover(ctx, env, []Provider{devinProvider{}}).Sessions
	// Not finished, as far as anyone can tell: a wait for its reply goes on.
	if len(got) != 1 || got[0].NativeID != "devin-3" || got[0].Status != StatusWorking {
		t.Fatalf("listed %+v, want only the new devin-3, working", got)
	}
	records, _ := env.devinRecords()
	if len(records) != 1 || records[0].ID != "devin-3" {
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
	api := devintest.NewAPI(t)
	_, err := Launch(context.Background(), devinEnv(t, api), []Provider{devinProvider{}}, LaunchOptions{Kind: Devin})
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
	api := devintest.NewAPI(t)
	newEnv := devinEnv(t, api)
	ctx := context.Background()
	env, _ := newEnv()

	res, err := launchDevin(ctx, env, LaunchOptions{Kind: Devin, Name: "fix-ci", Prompt: "fix CI", StartedBy: Starter{ID: "laptop/pi-1234"}})
	if err != nil {
		t.Fatal(err)
	}
	prompt := api.Said("devin-1")[0]
	if !strings.Contains(prompt, "fix CI") || !strings.Contains(prompt, "started by the agent laptop/pi-1234") {
		t.Fatalf("Devin was given %q", prompt)
	}

	var got []delivery
	relay := devinRelay(newEnv, &got)
	// A session still working is not relayed.
	api.SetStatus("devin-1", "running", "working")
	if err := relay.Pass(ctx); err != nil || len(got) != 0 {
		t.Fatalf("relayed while working: %v, %+v", err, got)
	}
	// Done: found done once, then again, which is when it goes.
	api.SetStatus("devin-1", "running", "waiting_for_user")
	if err := relay.Pass(ctx); err != nil || len(got) != 0 {
		t.Fatalf("relayed on the first sight of done: %v, %+v", err, got)
	}
	if err := relay.Pass(ctx); err != nil || len(got) != 1 {
		t.Fatalf("pass = %v, deliveries %+v", err, got)
	}
	d := got[0]
	if d.to != "laptop/pi-1234" || d.from != "Devin session "+res.Session.ID || !strings.Contains(d.text, devintest.Answer("fix CI")) ||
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
	if len(got) != 2 || got[1].to != "cc-9999" || !strings.Contains(got[1].text, devintest.Answer("[context-drop]")) || strings.Contains(got[1].text, devintest.Answer("fix CI")) {
		t.Fatalf("second answer = %+v", got)
	}
}

// Nothing is awaited, so nothing is read: no Devin call is made for a session no one asked for.
func TestDevinRelayLeavesUnaskedSessionsAlone(t *testing.T) {
	api := devintest.NewAPI(t)
	newEnv := devinEnv(t, api)
	env, _ := newEnv()
	if _, err := launchDevin(context.Background(), env, LaunchOptions{Kind: Devin, Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	before := api.Calls()
	var got []delivery
	if err := devinRelay(newEnv, &got).Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || api.Calls() != before {
		t.Fatalf("read Devin for a session no one awaits: %d calls, %+v", api.Calls()-before, got)
	}
}

// An answer that could not be delivered is tried again.
func TestDevinRelayRetriesFailedDelivery(t *testing.T) {
	api := devintest.NewAPI(t)
	newEnv := devinEnv(t, api)
	env, _ := newEnv()
	if _, err := launchDevin(context.Background(), env, LaunchOptions{Kind: Devin, Prompt: "x", StartedBy: Starter{ID: "cc-1"}}); err != nil {
		t.Fatal(err)
	}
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

// A session Devin made, whose prompt then failed, is remembered: it can still be read, messaged, and stopped.
func TestDevinLaunchRemembersASessionWhosePromptFailed(t *testing.T) {
	acp := devintest.NewACP(t)
	home := t.TempDir()
	vars := map[string]string{"CONTEXT_DROP_HOME": home, "CONTEXT_DROP_DEVIN_BIN": acp.Bin}
	for _, kv := range acp.Env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	env := &Env{Home: home, Getenv: func(k string) string { return vars[k] }}
	if _, err := launchDevin(context.Background(), env, LaunchOptions{Kind: Devin, Name: "Fix CI", Prompt: "fix CI " + devintest.FailPrompt, StartedBy: Starter{ID: "cc-1"}}); err == nil {
		t.Fatal("a failed prompt was reported as a start")
	}
	records, _ := env.devinRecords()
	if len(records) != 1 || records[0].ID != "devin-1" || records[0].Pending {
		t.Fatalf("records = %+v, want devin-1 remembered with no answer awaited", records)
	}
}

// With no API key, the Devin CLI is found where its installer puts it even when it is not on PATH, as in a
// daemon set up before Devin was installed.
func TestDevinCLIIsFoundOffThePath(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin", "devin")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	env := &Env{Home: home, Getenv: func(string) string { return "" }}
	if got, ok := env.DevinCLI(); !ok || got != bin {
		t.Fatalf("DevinCLI = %q, %v; want %s", got, ok, bin)
	}
}

// An answer is still awaited from a session too new to be on Devin's list, and given up on once it is old.
func TestDevinRelayWaitsForASessionNotListedYet(t *testing.T) {
	api := devintest.NewAPI(t)
	newEnv := devinEnv(t, api)
	env, _ := newEnv()
	if _, err := launchDevin(context.Background(), env, LaunchOptions{Kind: Devin, Prompt: "x", StartedBy: Starter{ID: "cc-1"}}); err != nil {
		t.Fatal(err)
	}
	api.Forget("devin-1")
	var got []delivery
	relay := devinRelay(newEnv, &got)
	if err := relay.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if records, _ := env.devinRecords(); len(records) != 1 || !records[0].Pending {
		t.Fatalf("records = %+v, want the answer still awaited", records)
	}
	if err := env.updateDevin("devin-1", func(r *devinRecord) { r.Started = time.Now().Add(-time.Hour) }); err != nil {
		t.Fatal(err)
	}
	if err := relay.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if records, _ := env.devinRecords(); len(records) != 1 || records[0].Pending || len(got) != 0 {
		t.Fatalf("records = %+v, delivered %+v; want the answer given up on", records, got)
	}
}

// Devin's messages may come with no event ID: an answer is still found done twice before it goes.
func TestDevinRelayConfirmsAnAnswerWithNoEventID(t *testing.T) {
	api := devintest.NewAPI(t)
	api.NoEventIDs = true
	newEnv := devinEnv(t, api)
	ctx := context.Background()
	env, _ := newEnv()
	if _, err := launchDevin(ctx, env, LaunchOptions{Kind: Devin, Name: "Fix CI", Prompt: "fix CI", StartedBy: Starter{ID: "cc-1"}}); err != nil {
		t.Fatal(err)
	}
	var got []delivery
	relay := devinRelay(newEnv, &got)
	api.SetStatus("devin-1", "running", "waiting_for_user")
	if err := relay.Pass(ctx); err != nil || len(got) != 0 {
		t.Fatalf("relayed on the first sight of done: %v, %+v", err, got)
	}
	if err := relay.Pass(ctx); err != nil || len(got) != 1 {
		t.Fatalf("pass = %v, deliveries %+v", err, got)
	}
}

func TestDevinEndedAnswerKeepsANewerPendingReply(t *testing.T) {
	api := devintest.NewAPI(t)
	newEnv := devinEnv(t, api)
	env, _ := newEnv()
	ctx := context.Background()
	if _, err := launchDevin(ctx, env, LaunchOptions{Kind: Devin, Prompt: "task", StartedBy: Starter{ID: "cc-1"}}); err != nil {
		t.Fatal(err)
	}
	api.SetStatus("devin-1", "exit", "")
	Discover(ctx, env, []Provider{devinProvider{}})
	calls := 0
	relay := DevinRelay{NewEnv: newEnv, Deliver: func(context.Context, string, string, string) error {
		calls++
		return env.expectDevinReply("devin-1", "cc-2")
	}}
	for i := 0; i < 2; i++ {
		if err := relay.Pass(ctx); err != nil || calls != i {
			t.Fatalf("pass %d: calls %d, err %v", i, calls, err)
		}
	}
	records, err := env.devinRecords()
	if err != nil || len(records) != 1 || !records[0].Pending || records[0].ReplyTo != "cc-2" {
		t.Fatalf("records %+v, err %v", records, err)
	}
}
