package harnesses

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agents "contextdrop.dev/context-drop/mods/agents/api"
)

func TestWriterThread(t *testing.T) {
	const id = "01a2cafa-e687-73b3-bb67-f517c9d9519a"
	const lock = "n/private/home/thread-writer-locks/" + id + ".lock\n"
	for files, want := range map[string]string{
		lock: id, lock + lock: id, lock + strings.Replace(lock, "01a2", "02a2", 1): "",
		"p101\nn/elsewhere/" + id + ".lock\n": "", strings.Replace(lock, id, "not-a-uuid", 1): "",
	} {
		if got := writerThread("/private/home/thread-writer-locks", files); got != want {
			t.Fatal(files, got)
		}
	}
}

func TestSessionSelection(t *testing.T) {
	for _, args := range [][]string{{"--continue"}, {"--standalone", "--session=ses_user"}, {"run", "-v"}, {"run", "--fork"}, {"run", "-s", "ses_user"}, {"serve"}, {"run", "--server", "http://example.invalid"}} {
		cmd := exec.Command("opencode", args...)
		before := slices.Clone(cmd.Args)
		if openCodeSession(cmd, agents.Launch{Args: args}) != "" || !slices.Equal(cmd.Args, before) {
			t.Fatal(args, cmd.Args)
		}
	}
}

// Real child binaries, empty homes, synthetic relay and loopback provider.
// Hold the first request until the adapter has accepted the message.
func TestLiveQueueConsumers(t *testing.T) {
	if os.Getenv("CDROP_TEST_LIVE_DELIVERY") != "1" {
		t.Skip("requires local Codex, lsof, OpenCode and sqlite3")
	}
	for _, kind := range []string{"codex", "opencode"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			home := t.TempDir()
			const marker = "fixture-97fe3 雪 $(literal)"
			var ready, accepted atomic.Bool
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if bytes.Contains(body, []byte("original-test-request")) {
					ready.Store(true)
				}
				select {
				case <-release:
				case <-ctx.Done():
					return
				}
				http.Error(w, "offline", 400)
			}))
			defer model.Close()
			defer unblock()
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var q struct {
					Name  string
					Input struct{ ID string }
				}
				if json.NewDecoder(r.Body).Decode(&q) != nil || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("unexpected relay request")
					return
				}
				switch q.Name {
				case "messages.inbox":
					if ready.Load() && !accepted.Load() {
						fmt.Fprintf(w, `{"op":"result","result":[{"id":"one","to":"agent:test","body":%q}]}`, marker)
					} else {
						fmt.Fprint(w, `{"op":"result","result":[]}`)
					}
				case "messages.read":
					if q.Input.ID != "one" || accepted.Swap(true) {
						t.Error("unexpected receipt")
					}
					fmt.Fprint(w, `{"op":"result","result":{"id":"one"}}`)
				default:
					t.Error(q.Name)
				}
			}))
			defer relay.Close()
			r := Runner{RelayURL: relay.URL, Env: []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/opt/homebrew/bin", "CDROP_LIVE_MESSAGES=1"}}
			work := agents.Work{Agent: agents.Agent{ID: "agent:test"}, Token: "fixture", Launch: agents.Launch{Kind: kind, Dir: home, Prompt: "original-test-request"}}
			if kind == "codex" {
				if _, err := exec.LookPath("lsof"); err != nil {
					t.Fatal(err)
				}
				r.Env = append(r.Env, "CODEX_HOME="+home, "OPENAI_API_KEY=fixture")
				cfg := fmt.Sprintf(`model_provider="fixture"
model="gpt-5.4"
[model_providers.fixture]
name="Fixture"
base_url="%s/v1"
wire_api="responses"
[analytics]
enabled=false
`, model.URL)
				if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
					t.Fatal(err)
				}
				work.Launch.Args = []string{"--skip-git-repo-check", "--json"}
			} else {
				r.Env = append(r.Env, "OPENCODE_DISABLE_MODELS_FETCH=true", "OPENCODE_DISABLE_AUTOUPDATE=true", fmt.Sprintf(`OPENCODE_CONFIG_CONTENT={"provider":{"fixture":{"npm":"@ai-sdk/openai-compatible","name":"fixture","options":{"baseURL":"%s/v1","apiKey":"synthetic"},"models":{"offline":{"name":"offline"}}}}}`, model.URL))
				work.Launch.Args = []string{"--standalone", "--model", "fixture/offline", "--format", "json"}
			}
			cmd, err := r.Command(work)
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			cmd.Stdout = &output
			cmd.Stderr = &output
			cleanup, err := r.Start(ctx, cmd, work)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			done := make(chan struct{})
			go func() { cmd.Wait(); close(done) }()
			defer func() {
				cmd.Process.Kill()
				<-done
				if t.Failed() {
					t.Log(output.String())
				}
			}()
			for !accepted.Load() {
				select {
				case <-done:
					t.Fatal("child exited before acceptance")
				case <-ctx.Done():
					t.Fatal("no receipt", ready.Load())
				case <-time.After(50 * time.Millisecond):
				}
			}
			if kind == "opencode" {
				id := cmd.Args[slices.Index(cmd.Args, "--session")+1]
				b, err := exec.CommandContext(ctx, "sqlite3", "-readonly", filepath.Join(home, ".local/share/opencode/opencode.db"), "SELECT session_id, payload FROM session_inbox").CombinedOutput()
				if err != nil || !bytes.Contains(b, []byte(id)) || !bytes.Contains(b, []byte(marker)) {
					t.Fatal("wrong session inbox", string(b), err)
				}
				return
			}
			id := codexThread(ctx, cmd)
			b, err := exec.CommandContext(ctx, "sqlite3", "-readonly", filepath.Join(home, "queue_1.sqlite"), "SELECT thread_id,payload_json FROM queued_items").CombinedOutput()
			if err != nil || id == "" || !bytes.Contains(b, []byte(id)) || !bytes.Contains(b, []byte(marker)) {
				t.Fatal("wrong Codex queue", string(b), err)
			}
		})
	}
}

func TestConsumerRefusals(t *testing.T) {
	for _, args := range [][]string{{"--remote=unix:///tmp/fixture"}, {"exec", "--remote", "ws://example.invalid"}, {"app-server"}, {"--cloud"}} {
		if localCodex(args) {
			t.Fatal("accepted non-local Codex", args)
		}
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode")
	child := exec.Command(bin)
	child.Env = []string{"CDROP_RELAY_TOKEN=private", "CDROP_INBOX_SOCKET=private", "HOME=" + dir}
	for _, tc := range []struct {
		reply string
		want  disposition
	}{
		{`{"data":{"id":"msg_test","sessionID":"ses_wrong"}}`, uncertain},
		{`{"data":{"sessionID":"ses_test"}}`, uncertain},
		{`{"data":{"id":"msg_test","sessionID":"ses_test"}}`, accepted},
	} {
		script := `#!/bin/sh
test -z "$CDROP_RELAY_TOKEN$CDROP_INBOX_SOCKET" || exit 1
echo '` + tc.reply + `'
`
		if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if got := (openCodeInbox{"ses_test", false}).deliver(t.Context(), child, "test"); got != tc.want {
			t.Fatal(tc.reply, got)
		}
	}
}
