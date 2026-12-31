package server_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	local "contextdrop.dev/context-drop/client"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	messages "contextdrop.dev/context-drop/mods/messages/api"
)

// Real Pi and Codex terminals plus a managed Claude CLI, with isolated
// homes and loopback-only model fixtures.
func liveDelivery(t *testing.T, dir string, store local.Store, profile local.Profile, ownerCall func(string, any, any)) {
	pi, err := exec.LookPath("pi")
	if err != nil {
		t.Fatal(err)
	}
	bin := harness.Build(t, "../../cmd/cdrop")
	cli := filepath.Join(bin, "cdrop")
	home := t.TempDir()
	const body = "disposable 雪 $(literal)\nnext line"
	modelSeen := make(chan bool, 1)
	codexSeen := make(chan bool, 1)
	claudeSeen := make(chan bool, 1)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		_, _ = io.Copy(&b, r.Body)
		if strings.HasSuffix(r.URL.Path, "/responses") {
			if strings.Contains(b.String(), "disposable 雪") {
				select {
				case codexSeen <- true:
				default:
				}
			}
			http.Error(w, "offline fixture", 400)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/messages") {
			select {
			case claudeSeen <- strings.Contains(b.String(), "disposable 雪"):
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"type":"message","role":"assistant","model":"synthetic","id":"test","content":[{"type":"text","text":"fixture"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			return
		}
		select {
		case modelSeen <- strings.Contains(b.String(), "disposable 雪"):
		default:
		}
		http.Error(w, "offline fixture", 400)
	}))
	defer model.Close()
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(home+"/models.json", fmt.Sprintf(`{"providers":{"fixture":{"baseUrl":%q,"api":"openai-completions","apiKey":"synthetic","models":[{"id":"offline","name":"offline","contextWindow":8192,"maxTokens":512}]}}}`, model.URL))
	if err := os.Symlink(mustPath(t, "claude"), bin+"/claude"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mustPath(t, "codex"), bin+"/codex"); err != nil {
		t.Fatal(err)
	}
	write(home+"/config.toml", fmt.Sprintf(`model_provider="fixture"
model="gpt-5.4"
[model_providers.fixture]
name="Fixture"
base_url="%s/v1"
wire_api="responses"
[analytics]
enabled=false
`, model.URL))
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	command := func(name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + home, "OPENAI_API_KEY=fixture", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "ANTHROPIC_API_KEY=fixture", "ANTHROPIC_BASE_URL=" + model.URL, "DISABLE_AUTOUPDATER=1", "PATH=" + bin + ":" + filepath.Dir(pi) + ":" + filepath.Dir(mustPath(t, "node")) + ":/usr/bin:/bin:/usr/sbin", "CDROP_HOME=" + dir, "CDROP_LIVE_MESSAGES=1", "CDROP_ALLOW_START=1", "PI_CODING_AGENT_DIR=" + home, "PI_SKIP_VERSION_CHECK=1", "TERM=xterm-256color"}
		return cmd
	}
	daemon := command(cli, "daemon", profile.Server)
	daemon.Stderr = os.Stderr
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); daemon.Wait() }()
	client, err := store.Local(ctx, profile)
	if err != nil {
		t.Fatal(err)
	}
	until := func(label string, ok func() bool) {
		t.Helper()
		for !ok() {
			select {
			case <-ctx.Done():
				t.Fatal(label, ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	until("daemon", func() bool { _, err := agents.List(client, agents.ListInput{}); return err == nil })
	tmux := func(args ...string) string {
		t.Helper()
		out, err := command("tmux", append([]string{"-S", dir + "/tmux", "-f", "/dev/null"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		return string(out)
	}
	tmux("new-session", "-d", "-x", "110", "-y", "35", cli, "pi", "--no-session", "--no-tools", "--provider", "fixture", "--model", "offline")
	defer func() { exec.Command("tmux", "-S", dir+"/tmux", "kill-server").Run() }()
	var interactive agents.Agent
	until("terminal", func() bool {
		list, _ := agents.List(client, agents.ListInput{})
		for _, a := range list {
			if a.Kind == "pi" && a.State == "running" {
				interactive = a
				return true
			}
		}
		return false
	})
	defer func() {
		if t.Failed() && ctx.Err() == nil {
			t.Log(tmux("capture-pane", "-p"))
		}
	}()
	deliver := func(a agents.Agent) {
		t.Helper()
		sent, err := messages.Send(client, messages.SendInput{To: a.ID, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		until("receipt "+a.Kind, func() bool {
			list, _ := messages.List(client, messages.ListInput{})
			for _, m := range list {
				if m.ID == sent[0].ID && m.ReadAt != nil {
					return true
				}
			}
			return false
		})
	}
	deliver(interactive)
	select {
	case seen := <-modelSeen:
		if !seen {
			t.Fatal("missing input")
		}
	case <-ctx.Done():
		t.Fatal("missing model request")
	}
	tmux("send-keys", "C-c")
	time.Sleep(150 * time.Millisecond)
	tmux("send-keys", "C-c")
	until("terminal cleanup", func() bool {
		s, err := agents.Read(client, interactive.ID)
		return err == nil && s.Output == "" && s.Agent.State == "stopped"
	})
	tmux("new-session", "-d", "-x", "110", "-y", "35", cli, "codex", "--no-daemon", "initial fixture turn")
	until("Codex terminal", func() bool {
		list, _ := agents.List(client, agents.ListInput{})
		for _, a := range list {
			if a.Kind == "codex" && a.State == "running" {
				interactive = a
				return true
			}
		}
		return false
	})
	deliver(interactive)
	select {
	case <-codexSeen:
	case <-ctx.Done():
		t.Fatal("no Codex model request")
	}
	until("Codex cleanup", func() bool {
		s, err := agents.Read(client, interactive.ID)
		if err == nil && s.Agent.State != "running" {
			if s.Output != "" {
				t.Fatal("terminal output uploaded")
			}
			return true
		}
		// Codex can exit after one interrupt or first cancel a running turn.
		_ = command("tmux", "-S", dir+"/tmux", "send-keys", "C-c").Run()
		return false
	})
	var managed agents.Agent
	ownerCall("agents.start", agents.StartInput{MachineID: profile.Machine, Launch: agents.Launch{Kind: "claude", Dir: home, Args: []string{"--tools", "", "--model", "claude-sonnet-4-5"}, Prompt: "offline"}}, &managed)
	deliver(managed)
	select {
	case seen := <-claudeSeen:
		if !seen {
			t.Fatal("missing Claude input")
		}
	case <-ctx.Done():
		t.Fatal("no Claude request")
	}
	until("managed context", func() bool {
		s, err := agents.Read(client, managed.ID)
		return err == nil && s.Agent.State == "stopped" && strings.Contains(s.Output, "fixture")
	})
}
func mustPath(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
