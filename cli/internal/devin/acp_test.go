package devin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/devin/devintest"
)

// TestMain lets the test binary stand in for `devin acp --cloud` (devintest.NewACP).
func TestMain(m *testing.M) {
	if devintest.ServeACPIfAsked() {
		return
	}
	os.Exit(m.Run())
}

func fakeCLI(t *testing.T) (*CLI, devintest.ACP) {
	acp := devintest.NewACP(t)
	return &CLI{Bin: acp.Bin, Env: acp.Env, Grace: 20 * time.Millisecond}, acp
}

// A session is started, listed, read, messaged, and stopped through the CLI's ACP relay, one short-lived
// process per call.
func TestCLIBackendLifecycle(t *testing.T) {
	cli, acp := fakeCLI(t)
	ctx := context.Background()
	s, err := cli.Create(ctx, CreateRequest{Prompt: "fix CI"})
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "devin-1" || s.OrgID != devintest.OrgID || s.URL != "https://app.devin.ai/sessions/1" {
		t.Fatalf("created %+v", s)
	}
	got, err := cli.Statuses(ctx, []string{"devin-1", "devin-9"})
	if err != nil {
		t.Fatal(err)
	}
	if l, ok := got["devin-1"]; !ok || l.Session.Status != StatusRunning || l.Session.StatusDetail != DetailWaitingForUser || l.Session.Title != "t-devin-1" {
		t.Fatalf("statuses = %+v", got)
	}
	if _, ok := got["devin-9"]; ok {
		t.Fatal("a session Devin does not list was reported")
	}
	if err := cli.Send(ctx, "devin-1", "add a test"); err != nil {
		t.Fatal(err)
	}
	msgs, err := cli.Messages(ctx, "devin-1")
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{{"user", "fix CI"}, {"devin", "done: fix CI"}, {"user", "add a test"}, {"devin", "done: add a test"}}
	if len(msgs) != len(want) {
		t.Fatalf("messages = %+v", msgs)
	}
	for i, w := range want {
		if msgs[i].Source != w[0] || msgs[i].Text != w[1] || Time(msgs[i].CreatedAt).IsZero() || msgs[i].EventID == "" {
			t.Fatalf("message %d = %+v, want %v", i, msgs[i], w)
		}
	}
	if _, err := cli.Stop(ctx, "devin-1"); err != nil {
		t.Fatal(err)
	}
	if !acp.Sessions()["devin-1"].Cancelled {
		t.Fatal("stop did not cancel the turn")
	}
}

func TestCLIBackendWithoutTheCLI(t *testing.T) {
	_, err := (&CLI{Bin: filepath.Join(t.TempDir(), "no-devin")}).Create(context.Background(), CreateRequest{Prompt: "x"})
	if !errors.Is(err, ErrNoCLI) {
		t.Fatalf("err = %v", err)
	}
}

func TestCLIBackendRefusesSessionsDevinDoesNotHave(t *testing.T) {
	cli, _ := fakeCLI(t)
	if _, err := cli.Messages(context.Background(), "devin-404"); err == nil {
		t.Fatal("loaded a session that does not exist")
	}
}

// A session past the pages read is not reported gone: it comes back with an error, so it is kept.
func TestCLIBackendSaysWhichSessionsAShortListDidNotReach(t *testing.T) {
	cli, _ := fakeCLI(t)
	ctx := context.Background()
	for _, p := range []string{"a", "b"} {
		if _, err := cli.Create(ctx, CreateRequest{Prompt: p}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := cli.Statuses(ctx, []string{"devin-1", "devin-2", "devin-9"})
	if err != nil || got["devin-1"].Err != nil || got["devin-2"].Err != nil || len(got) != 2 {
		t.Fatalf("the whole list: %+v, %v", got, err)
	}
	old := acpListPages
	t.Cleanup(func() { acpListPages = old })
	acpListPages = 1
	got, err = cli.Statuses(ctx, []string{"devin-1", "devin-2"})
	if err != nil || got["devin-1"].Err != nil {
		t.Fatalf("one page: %+v, %v", got, err)
	}
	if l, ok := got["devin-2"]; !ok || l.Err == nil {
		t.Fatalf("a session on an unread page = %+v, %v; want it reported with an error", l, ok)
	}
}

func TestCLIStopRejectsStaleIdleStatus(t *testing.T) {
	cli, _ := fakeCLI(t)
	cli.Env = append(cli.Env, "FAKE_ACP_IGNORE_CANCEL=1")
	s, err := cli.Create(context.Background(), CreateRequest{Prompt: "task"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	if _, err := cli.Stop(ctx, s.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stale idle status: %v", err)
	}
}

func TestCLIStopCancelsEvenBeforeSessionAppearsInList(t *testing.T) {
	cli, acp := fakeCLI(t)
	cli.Env = append(cli.Env, "FAKE_ACP_EMPTY_LIST=1")
	ctx := context.Background()
	s, err := cli.Create(ctx, CreateRequest{Prompt: "task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Stop(ctx, s.ID); err == nil {
		t.Fatal("reported an unconfirmed cancellation")
	}
	if !acp.Sessions()[s.ID].Cancelled {
		t.Fatal("missing cancellation for a loaded but unlisted session")
	}
}
