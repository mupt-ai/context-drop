package harnesses

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agents "contextdrop.dev/context-drop/mods/agents/api"
)

func TestAcceptedDelivery(t *testing.T) {
	var reads atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name  string
			Input struct{ ID string }
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil || r.Header.Get("Authorization") != "Bearer test-agent" {
			t.Error("bad request")
			return
		}
		switch q.Name {
		case "messages.inbox":
			if reads.Load() >= 2 {
				fmt.Fprint(w, `{"op":"result","result":[]}`)
				return
			}
			fmt.Fprint(w, `{"op":"result","result":[{"id":"one","to":"agent:a","body":"hello"}]}`)
		case "messages.read":
			if q.Input.ID != "one" {
				t.Error(q.Input)
			}
			if reads.Add(1) == 1 {
				http.Error(w, "lost", 503)
				return
			}
			fmt.Fprint(w, `{"op":"result","result":{"id":"one"}}`)
		default:
			t.Error(q.Name)
		}
	}))
	defer relay.Close()
	r := Runner{RelayURL: relay.URL}
	w := agents.Work{Agent: agents.Agent{ID: "agent:a"}, Token: "test-agent", Launch: agents.Launch{Kind: "codex"}}
	cmd, err := r.Command(w)
	if err != nil {
		t.Fatal(err)
	}
	n := len(cmd.Env)
	off, err := r.Attach(t.Context(), cmd, w)
	if err != nil || len(cmd.Env) != n {
		t.Fatal("unexpected opt-in", err)
	}
	off()
	r.Env = []string{"CDROP_LIVE_MESSAGES=1", "CDROP_LIVE_MESSAGES=0"}
	off, err = r.Attach(t.Context(), cmd, w)
	if err != nil || len(cmd.Env) != n {
		t.Fatal("last setting disabled delivery", err)
	}
	off()
	r.Env = []string{"CDROP_LIVE_MESSAGES=1"}
	closeInbox, err := r.Attach(t.Context(), cmd, w)
	if err != nil {
		t.Fatal(err)
	}
	defer closeInbox()
	path := strings.TrimPrefix(cmd.Env[n], "CDROP_INBOX_SOCKET=")
	for _, ack := range []string{"", "wrong", "one", ""} {
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		var msg envelope
		err = json.NewDecoder(conn).Decode(&msg)
		if reads.Load() == 2 {
			conn.Close()
			if err == nil {
				t.Fatal("replayed accepted message")
			}
			break
		}
		if err != nil || msg.ID != "one" || reads.Load() != 0 {
			t.Fatal(msg, err, reads.Load())
		}
		if ack != "" {
			fmt.Fprintf(conn, `{"accepted":%q}`, ack)
		}
		conn.Close()
	}
	if reads.Load() != 2 {
		t.Fatal(reads.Load())
	}
}

func TestPiSubcommandPassthrough(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "pi")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
printf '%s\n' "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	r := Runner{Env: []string{"CDROP_LIVE_MESSAGES=1"}, RelayURL: "http://127.0.0.1", Binaries: map[string]string{"pi": bin}}
	for _, name := range []string{"install", "remove", "uninstall", "update", "list", "config", "auth", "mcp"} {
		t.Run(name, func(t *testing.T) {
			args := []string{name, "local fixture", "-l"}
			w := agents.Work{Token: "test-agent", Launch: agents.Launch{Kind: "pi", Args: args}}
			cmd, err := r.Command(w)
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			cmd.Stdout = &out
			closeInbox, err := r.Start(t.Context(), cmd, w)
			if err != nil {
				t.Fatal(err)
			}
			defer closeInbox()
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if out.String() != strings.Join(args, "\n")+"\n" || envValue(cmd.Env, "CDROP_INBOX_SOCKET") != "" {
				t.Fatalf("unexpected delivery adapter for %q", out.String())
			}
		})
	}
}
