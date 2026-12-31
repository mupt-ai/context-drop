package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	local "contextdrop.dev/context-drop/client"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	agents "contextdrop.dev/context-drop/mods/agents/api"
)

func workerReconnect(t *testing.T, store local.Store, profile local.Profile, dir string, sockets <-chan net.Conn, request func(string, string, string, string, int) *http.Response) {
	bin := harness.Build(t, "../../cmd/cdrop")
	cli := filepath.Join(bin, "cdrop")
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(`#!/bin/sh
set -e
echo private-output
case "$1" in
 managed) echo $$ > managed-pid; printf %s "$CDROP_RELAY_TOKEN" > managed-token ;;
 term) echo ready > term-ready ;;
 fail) exit 7 ;;
 *) printf %s "$CDROP_AGENT_ID" > local-id ;;
esac
exec /bin/sleep 40
`), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, cli, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "PATH=" + bin, "CDROP_HOME=" + dir, "CDROP_ALLOW_START=1"}
		return cmd
	}
	server := command("daemon", profile.Server)
	server.Stderr = os.Stderr
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { server.Process.Signal(os.Interrupt); server.Wait() }()
	var socket net.Conn
	select {
	case socket = <-sockets:
	case <-ctx.Done():
		t.Fatal("no machine socket")
	}
	daemon, err := store.Local(ctx, profile)
	if err != nil {
		t.Fatal(err)
	}
	wait := func(label string, ready func() bool) {
		t.Helper()
		for !ready() {
			select {
			case <-ctx.Done():
				t.Fatal(label, ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	owner := func(name string, input any) agents.Agent {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"name": name, "input": input})
		resp := request("POST", "/invoke", string(b), profile.Server, 200)
		var r struct{ Result agents.Agent }
		if json.NewDecoder(resp.Body).Decode(&r) != nil || r.Result.ID == "" {
			t.Fatal(name)
		}
		return r.Result
	}
	wrapped := command("codex", "term")
	if err := wrapped.Start(); err != nil {
		t.Fatal(err)
	}
	wait("wrapped child", func() bool { _, err := os.Stat(filepath.Join(dir, "term-ready")); return err == nil })
	if err := wrapped.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := wrapped.Wait(); err == nil || ctx.Err() != nil {
		t.Fatal("SIGTERM did not terminate child", err)
	}
	managed := owner("agents.start", agents.StartInput{MachineID: profile.Machine, Launch: agents.Launch{Kind: "codex", Dir: dir, Args: []string{"managed"}}})
	wait("managed launch", func() bool {
		s, err := agents.Read(daemon, managed.ID)
		return err == nil && s.Agent.State == "running" && strings.Contains(s.Output, "private-output")
	})
	token, err := os.ReadFile(filepath.Join(dir, "managed-token"))
	if err != nil {
		t.Fatal(err)
	}
	status := func() int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, "GET", profile.Server+"/discover", nil)
		req.Header.Set("Authorization", "Bearer "+string(token))
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		return r.StatusCode
	}
	if status() != 200 {
		t.Fatal("missing live agent credential")
	}
	child := command("codex", "wait")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	var id string
	wait("local registration", func() bool { b, _ := os.ReadFile(filepath.Join(dir, "local-id")); id = string(b); return id != "" })
	if err := child.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	wait("abandoned child", func() bool {
		a, err := agents.Get(daemon, managed.ID)
		return err == nil && a.State == "failed"
	})
	wait("agent revocation", func() bool { return status() == 401 })
	pidText, err := os.ReadFile(filepath.Join(dir, "managed-pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidText)))
	if err != nil || pid <= 0 {
		t.Fatal("invalid managed pid")
	}
	if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Fatal("managed process survived disconnect")
	}
	if a, err := agents.Get(daemon, id); err != nil || a.State != "running" {
		t.Fatal(a, err)
	}
	if a := owner("agents.stop", agents.ByID{ID: id}); a.State != "stopping" {
		t.Fatal(a)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	if s, err := agents.Read(daemon, id); err != nil || s.Agent.State != "stopped" || s.Output != "" {
		t.Fatal(s, err)
	}
	var exit *exec.ExitError
	if err := command("codex", "fail").Run(); !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatal(err)
	}
	rows, err := agents.List(daemon, agents.ListInput{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range rows {
		if a.ID != managed.ID && a.State == "failed" && a.Kind == "codex" {
			next := owner("agents.start", agents.StartInput{MachineID: profile.Machine, Launch: agents.Launch{Kind: "codex", Dir: dir, Args: []string{"managed"}}})
			wait("second managed launch", func() bool {
				m, err := agents.Read(daemon, next.ID)
				return err == nil && m.Agent.State == "running" && strings.Contains(m.Output, "private-output")
			})
			text, err := os.ReadFile(filepath.Join(dir, "managed-pid"))
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
			if err != nil || pid <= 0 {
				t.Fatal("invalid second pid")
			}
			if err := server.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			if err := server.Wait(); err != nil {
				t.Fatal(err)
			}
			if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				t.Fatal("managed child survived daemon exit")
			}
			return
		}
	}
	t.Fatal("missing failed native child")
}
