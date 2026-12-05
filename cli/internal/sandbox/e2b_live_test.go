//go:build e2blive

package sandbox

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLive drives a real E2B sandbox through its whole life. Run it with
//
//	E2B_API_KEY=... go test -tags e2blive -run TestLive -v ./internal/sandbox/
func TestLive(t *testing.T) {
	key := os.Getenv("E2B_API_KEY")
	if key == "" {
		t.Skip("E2B_API_KEY not set")
	}
	e := &E2B{Key: key}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	start := time.Now()
	b, err := e.Create(ctx, 2*time.Minute, map[string]string{"purpose": "context-drop-smoke"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("create: %s domain=%s token=%t (%s)", b.ID, b.Domain, b.Token != "", time.Since(start).Round(time.Millisecond))
	defer func() {
		if err := e.Kill(context.Background(), b.ID); err != nil {
			t.Errorf("kill: %v", err)
		} else {
			t.Logf("killed %s", b.ID)
		}
	}()

	start = time.Now()
	res, err := e.Run(ctx, b, "echo hi; echo err >&2; uname -a; whoami; pwd; exit 3", "", map[string]string{"SMOKE": "1"}, 4096)
	t.Logf("run (%s): exit=%d truncated=%t err=%v\nstdout=%q\nstderr=%q",
		time.Since(start).Round(time.Millisecond), res.ExitCode, res.Truncated, err, res.Stdout, res.Stderr)
	if err != nil || res.ExitCode != 3 || !strings.HasPrefix(res.Stdout, "hi\n") || res.Stderr != "err\n" {
		t.Errorf("unexpected run result")
	}

	res, err = e.Run(ctx, b, "seq 1 100000", "", nil, 64)
	t.Logf("truncated run: exit=%d truncated=%t err=%v stdout=%q", res.ExitCode, res.Truncated, err, res.Stdout)
	if !res.Truncated || !strings.HasSuffix(res.Stdout, "100000\n") {
		t.Errorf("expected the end of seq output")
	}

	tctx, tcancel := context.WithTimeout(ctx, 2*time.Second)
	start = time.Now()
	res, err = e.Run(tctx, b, "echo before; sleep 30", "", nil, 0)
	tcancel()
	t.Logf("timeout run (%s): stdout=%q err=%v", time.Since(start).Round(time.Millisecond), res.Stdout, err)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expected timeout error")
	}
	res, _ = e.Run(ctx, b, "pgrep -x sleep || echo none", "", nil, 0)
	t.Logf("after timeout, sleep processes: %q", res.Stdout)

	path := "/home/user/notes/smoke.txt"
	want := "persisted across pause\n"
	if err := e.WriteFile(ctx, b, path, []byte(want)); err != nil {
		t.Fatal(err)
	}
	got, err := e.ReadFile(ctx, b, path, 0)
	if err != nil || string(got) != want {
		t.Fatalf("read back: %q, %v", got, err)
	}
	if _, err := e.ReadFile(ctx, b, "/home/user/missing.txt", 0); err == nil {
		t.Errorf("expected error for missing file")
	} else {
		t.Logf("missing file: %v", err)
	}
	res, _ = e.Run(ctx, b, "stat -c '%U %a' "+path, "", nil, 0)
	t.Logf("owner/mode: %q", res.Stdout)

	start = time.Now()
	if err := e.Pause(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	t.Logf("pause: %s", time.Since(start).Round(time.Millisecond))
	if err := e.Pause(ctx, b.ID); err != nil {
		t.Errorf("second pause: %v", err)
	}

	start = time.Now()
	b2, err := e.Connect(ctx, b.ID, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("connect/resume: %s domain=%s token-same=%t (%s)", b2.ID, b2.Domain, b2.Token == b.Token, time.Since(start).Round(time.Millisecond))
	start = time.Now()
	got, err = e.ReadFile(ctx, b2, path, 0)
	if err != nil || string(got) != want {
		t.Fatalf("after resume: %q, %v", got, err)
	}
	t.Logf("file intact after resume (first read %s)", time.Since(start).Round(time.Millisecond))

	start = time.Now()
	b3, err := e.Connect(ctx, b.ID, 2*time.Minute)
	t.Logf("connect while running: err=%v (%s) id=%s", err, time.Since(start).Round(time.Millisecond), b3.ID)

	if _, err := e.Connect(ctx, "inobodyhome0000000000", time.Minute); err != ErrGone {
		t.Errorf("connect unknown: %v, want ErrGone", err)
	}
}
