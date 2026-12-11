package cli

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/devin/devintest"
	"contextdrop.dev/context-drop/internal/pool"
)

// A Devin session goes through the org as any agent does, and its answers come back to whoever asked: an
// agent on another machine starts one on laptop, hears Devin's answer, reads the session, writes to it and
// hears the answer to that, and stops it; an agent on laptop starts one there and hears its answer in its
// pane. Laptop reaches Devin with an API key, or with no key through the Devin CLI's own login.
func TestADevinSessionAnswersTheAgentsThatAskAcrossTheOrg(t *testing.T) {
	t.Run("api key", func(t *testing.T) {
		api := devintest.NewAPI(t)
		for k, v := range api.Env() {
			t.Setenv(k, v)
		}
		devinAcrossTheOrg(t, func(id string) bool { status, _ := api.Status(id); return status == "exit" })
	})
	t.Run("devin cli", func(t *testing.T) {
		acp := devintest.NewACP(t)
		t.Setenv("DEVIN_API_KEY", "")
		t.Setenv("CONTEXT_DROP_DEVIN_BIN", acp.Bin)
		for _, kv := range acp.Env {
			k, v, _ := strings.Cut(kv, "=")
			t.Setenv(k, v)
		}
		// ACP cancels a session's turn; it has no way to end a session.
		devinAcrossTheOrg(t, func(id string) bool { s := acp.Sessions()[id]; return s != nil && s.Cancelled })
	})
}

// devinAcrossTheOrg runs the test with laptop reaching Devin as the environment says; stopped reports
// whether Devin was told to stop the session with Devin's own ID.
func devinAcrossTheOrg(t *testing.T, stopped func(id string) bool) {
	ctx := context.Background()
	f := newFakeMachine(t, "darwin")
	here := f.agent(42, "/work/app")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--allow-start", "org", "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	// The daemon's relay, looking every 20ms rather than every 10s.
	old := relayDevin
	t.Cleanup(func() { relayDevin = old })
	// What the relay did, shown if the test fails.
	relayLog := &lockedBuffer{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the relay:\n%s", relayLog.String())
		}
	})
	relayDevin = func(ctx context.Context, _ *slog.Logger, m pool.Membership) {
		log := slog.New(slog.NewTextHandler(relayLog, nil))
		deliver := deliverFromDevin(m)
		(&agents.DevinRelay{NewEnv: newEnv, Machine: m.Machine, Log: log, Every: 20 * time.Millisecond,
			Deliver: func(ctx context.Context, to, from, text string) error {
				err := deliver(ctx, to, from, text)
				log.Info("relayed", "to", to, "from", from, "err", err)
				return err
			}}).Run(ctx)
	}
	runDaemon(t)

	// devbox, whose agent cx-00000003 asks.
	dctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	m, err := pool.Join(dctx, nil, server, token, "devbox")
	if err != nil {
		t.Fatal(err)
	}
	devbox := &remoteMachine{}
	go pool.Daemon{Membership: m, Local: devbox, Accept: pool.AcceptOrg, ScanEvery: 20 * time.Millisecond}.Run(dctx)
	org := pool.Client{Membership: m}
	waitFor(t, "both machines to connect", func() bool {
		list, err := org.Machines(ctx)
		return err == nil && len(list) == 2 && !slices.ContainsFunc(list, func(m pool.MachineInfo) bool { return !m.Online })
	})
	heard := func(text string) pool.LocalSend {
		t.Helper()
		var got pool.LocalSend
		waitFor(t, "devbox's agent to hear "+text, func() bool {
			devbox.mu.Lock()
			defer devbox.mu.Unlock()
			i := slices.IndexFunc(devbox.sent, func(s pool.LocalSend) bool { return strings.Contains(s.Text, text) })
			if i >= 0 {
				got = devbox.sent[i]
			}
			return i >= 0
		})
		return got
	}

	res, err := org.Start(ctx, pool.StartRequest{Machine: "laptop", Kind: agents.Devin, Name: "Fix CI", Prompt: "fix CI", Agent: "cx-00000003"})
	if err != nil {
		t.Fatal(err)
	}
	_, session, _ := pool.SplitID(res.ID)
	if !strings.HasPrefix(res.ID, "laptop/dv-") || res.Status != agents.LaunchRegistered {
		t.Fatalf("started %+v", res)
	}
	got := heard(devintest.Answer("fix CI"))
	if got.ID != "cx-00000003" || got.From != "Devin session "+session+"@laptop" || !strings.Contains(got.Text, "cdrop send "+res.ID) {
		t.Fatalf("devbox's agent was sent %+v", got)
	}
	read, err := org.Read(ctx, res.ID, pool.ReadOptions{})
	if err != nil || len(read.Entries) != 2 || !strings.HasPrefix(read.Entries[0].Text, "fix CI") || !strings.HasPrefix(read.Entries[1].Text, devintest.Answer("fix CI")) {
		t.Fatalf("read %s: %+v, %v", res.ID, read.Entries, err)
	}

	if _, err := org.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: res.ID}, Text: "add a test", Agent: "cx-00000003"}); err != nil {
		t.Fatal(err)
	}
	if got := heard("add a test"); strings.Contains(got.Text, devintest.Answer("fix CI")) {
		t.Fatalf("the second answer repeats the first: %q", got.Text)
	}

	// An agent on laptop starts one there, and hears the answer in its pane.
	f.inside(42)
	// A folder, an app, and how long to wait for a pane do not apply to a session in Devin's cloud, and --wait
	// prints its answer.
	out, said, err := executeRoot(t, "start", "devin", "--name", "Write The Docs", "--prompt", "write the docs",
		"--cwd", "/no/such/folder", "--in", "desktop", "--timeout", "0", "--wait", "--wait-timeout", "10s")
	if err != nil || !strings.HasPrefix(out, "dv-") || !strings.Contains(said, "Devin's cloud") || !strings.Contains(said, devintest.Answer("write the docs")) {
		t.Fatalf("start devin: %v\n%s%s", err, out, said)
	}
	inPane := func() bool {
		return slices.ContainsFunc(strings.Split(f.commands(), "\n"), func(c string) bool {
			return strings.HasPrefix(c, "tmux send-keys -t %42 -l --") && strings.Contains(c, devintest.Answer("write the docs"))
		})
	}
	for deadline := time.Now().Add(10 * time.Second); !inPane(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the answer never reached %s's pane; ran:\n%s", here, f.commands())
		}
	}
	if out, said, err := executeRoot(t, "list"); err != nil || !strings.Contains(out, session) {
		t.Fatalf("list: %v\n%s%s", err, out, said)
	}

	stop, err := org.Stop(ctx, pool.StopRequest{Target: pool.Selector{ID: res.ID}, Force: true})
	if err != nil || len(stop.Results) != 1 || stop.Results[0].Error != nil {
		t.Fatalf("stop: %+v, %v", stop, err)
	}
	if !stopped("devin-1") {
		t.Fatal("Devin was not told to stop the session")
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitFor waits up to ten seconds for cond.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
