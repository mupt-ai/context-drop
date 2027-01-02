package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	mail "contextdrop.dev/context-drop/mods/messages/api"
)

func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDispatchRestart(t *testing.T) {
	for _, outcome := range []string{"accepted", "lost response", "wrong receipt"} {
		t.Run(outcome, func(t *testing.T) {
			dir := privateDir(t)
			args := []string{dir, "slack", "T1", "C2", "agent:triage"}
			var sends, resumed atomic.Int32
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Name  string
					Input struct {
						Target, To, Body string
						After            int64
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				in := req.Input
				switch req.Name {
				case "slack.events":
					if in.Target != "C2" {
						t.Errorf("wrong scope %q", in.Target)
					}
					switch in.After {
					case 3:
						fmt.Fprint(w, `{"op":"result","result":[{"id":8,"event":{"Provider":"slack","Account":"T1","Target":"C2","Delivery":"d8","Text":"private-text"}}]}`)
					case 8:
						resumed.Add(1)
						fmt.Fprint(w, `{"op":"result","result":[]}`)
					default:
						t.Errorf("unexpected cursor %d", in.After)
					}
				case "messages.send":
					if sends.Add(1) != 1 || in.To != "agent:triage" || !strings.HasPrefix(in.Body, "Untrusted external event\n") || !strings.Contains(in.Body, "private-text") {
						t.Error("wrong or duplicate mail")
						return
					}
					data, err := os.ReadFile(filepath.Join(dir, "checkpoint.json"))
					var durable struct{ After, Pending int64 }
					if err != nil || json.Unmarshal(data, &durable) != nil || durable.After != 3 || durable.Pending != 8 || bytes.Contains(data, []byte("private-text")) || bytes.Contains(data, []byte("fake-token")) {
						t.Error("send without private durable intent")
					}
					if Run(context.Background(), append(args, "ack", "8"), io.Discard) == nil {
						t.Error("concurrent ack permitted")
					}
					switch outcome {
					case "lost response":
						http.Error(w, "private-text", 502)
						return
					case "wrong receipt":
						in.To = "person:other"
					}
					if err := json.NewEncoder(w).Encode(map[string]any{"op": "result", "result": []mail.Message{{ID: "receipt", Kind: "send", To: in.To, Body: in.Body}}}); err != nil {
						t.Error(err)
					}
				default:
					t.Errorf("unscoped call %s", req.Name)
				}
			}))
			defer relay.Close()
			t.Setenv("CDROP_RELAY_URL", relay.URL)
			t.Setenv("CDROP_RELAY_TOKEN", "fake-token")
			call := func(ok bool, op ...string) string {
				t.Helper()
				var out bytes.Buffer
				err := Run(t.Context(), append(args, op...), &out)
				if (err == nil) != ok || strings.Contains(fmt.Sprint(err, out.String()), "private-text") {
					t.Fatalf("%v: %v %s", op, err, out.String())
				}
				return out.String()
			}
			call(true, "init", "3")
			call(outcome == "accepted", "run")
			if outcome != "accepted" {
				call(false, "init", "0")
				call(false, "ack", "7")
				call(false, "run")
				if resumed.Load() != 0 {
					t.Fatal("advanced past uncertain mail")
				}
				call(true, "ack", "8")
			}
			before := resumed.Load()
			if out := call(true, "run"); sends.Load() != 1 || resumed.Load() != before+1 || !strings.Contains(out, `"after":8`) {
				t.Fatalf("restart failed: %s", out)
			}
		})
	}
}

func TestDispatchRefusesUnsafeEvents(t *testing.T) {
	var reads atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name  string
			Input struct{ After int64 }
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Name != "github.events" || req.Input.After != 6 {
			t.Error("unexpected send or cursor")
			return
		}
		account, target, id, text := "42", "org/repo#1", 7, "text"
		switch reads.Add(1) {
		case 1:
			account = "43"
		case 2:
			target = "org/repo#2"
		case 3:
			id = 6
		case 4:
			text = strings.Repeat("x", mail.MaxBodyBytes)
		default:
			t.Error("unexpected provider read")
		}
		fmt.Fprintf(w, `{"op":"result","result":[{"id":%d,"event":{"Provider":"github","Account":%q,"Target":%q,"Delivery":"delivery","Text":%q}}]}`, id, account, target, text)
	}))
	defer relay.Close()
	t.Setenv("CDROP_RELAY_URL", relay.URL)
	t.Setenv("CDROP_RELAY_TOKEN", "fixture")
	dir := privateDir(t)
	args := []string{dir, "github", "42", "org/repo#1", "person:reviewer"}
	if err := Run(t.Context(), append(args, "init", "6"), io.Discard); err != nil {
		t.Fatal(err)
	}
	for i := int32(1); i <= 4; i++ {
		if err := Run(t.Context(), append(args, "run"), io.Discard); err == nil || reads.Load() != i {
			t.Fatalf("unsafe event %d: %v", i, err)
		}
	}
	args[4] = "agent:other"
	if Run(t.Context(), append(args, "run"), io.Discard) == nil {
		t.Fatal("rebound route")
	}
	args[4] = "person:reviewer"
	if err := os.WriteFile(filepath.Join(dir, "checkpoint.json"), []byte(`{"after":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	if Run(t.Context(), append(args, "run"), io.Discard) == nil {
		t.Fatal("corrupt checkpoint accepted")
	}
}
