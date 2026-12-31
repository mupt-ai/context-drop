package harnesses

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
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
