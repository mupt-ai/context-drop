package dispatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"contextdrop.dev/context-drop/extensions"
	provider "contextdrop.dev/context-drop/extensions/api"
	gh "contextdrop.dev/context-drop/extensions/github/api"
	mail "contextdrop.dev/context-drop/mods/messages/api"
)

func TestWatchFeedScopeAndRestart(t *testing.T) {
	const generation = "12345678-1234-4567-8901-123456789abc"
	const kind = "pull_request.merged"
	var reads, sends atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name  string
			Input json.RawMessage
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("bad request")
			return
		}
		respond := func(v any) {
			if err := json.NewEncoder(w).Encode(map[string]any{"op": "result", "result": v}); err != nil {
				t.Error(err)
			}
		}
		switch req.Name {
		case "github.feed":
			var in provider.FeedInput
			if json.Unmarshal(req.Input, &in) != nil || in.Account != "42" || in.Target != "org/repo#7" || in.Kind != kind {
				t.Error("unscoped feed")
				return
			}
			step := reads.Add(1)
			if step == 1 {
				if in.Generation != "" || in.After != 0 {
					t.Error("replay at init")
				}
				respond(provider.Feed{Generation: generation, Cursor: 11})
				return
			}
			if in.Generation != generation {
				t.Error("lost installation generation")
				return
			}
			e := &extensions.Incoming{Provider: "github", Account: "42", Target: "org/repo#7", Kind: kind, Delivery: strings.Repeat("a", 64), Thread: gh.BranchThread("main", "fix/x"), Text: "private-title", Sender: "private-author"}
			f := provider.Feed{Generation: generation, Cursor: in.After + 1, Event: e}
			wantAfter := int64(11)
			switch step {
			case 2:
				f.Generation = "92345678-1234-4567-8901-123456789abc"
			case 3:
				e.Account = "43"
			case 4:
				e.Target = "org/other#7"
			case 5:
				e.Target = "org/repo#8"
			case 6:
				e.Kind = "pull_request.closed"
			case 7:
				f.Event = nil // empty result cannot silently advance
			case 8:
				e.Thread = ""
			case 9:
				wantAfter = 12
				e.Thread = gh.BranchThread("Main", "fix/x")
			case 10:
				wantAfter = 13
				e.Thread = gh.BranchThread("main", "fix/xx")
			case 11:
				wantAfter = 14
			case 12, 13:
				wantAfter = 15
				f.Event = nil
				f.Cursor = 15
			default:
				t.Error("unexpected feed read")
				return
			}
			if in.After != wantAfter {
				t.Errorf("step %d: cursor %d want %d", step, in.After, wantAfter)
			}
			respond(f)
		case "messages.send":
			var in mail.SendInput
			var item provider.Envelope
			if json.Unmarshal(req.Input, &in) != nil || in.To != "agent:triage" || json.Unmarshal([]byte(strings.TrimPrefix(in.Body, "Untrusted external event\n")), &item) != nil || item.ID != 15 || item.Event.Kind != kind || strings.Contains(in.Body, "private-") || sends.Add(1) != 1 {
				t.Error("unsafe or duplicate notification")
				return
			}
			respond([]mail.Message{{ID: "receipt", Kind: "send", To: in.To, Body: in.Body}})
		default:
			t.Errorf("unexpected %s", req.Name)
		}
	}))
	defer relay.Close()
	t.Setenv("CDROP_RELAY_URL", relay.URL)
	t.Setenv("CDROP_RELAY_TOKEN", "fixture")
	args := []string{privateDir(t), "github", "42", "org/repo#7", "agent:triage", "watch", "main", "fix/x", kind}
	for i, bad := range map[int]string{2: "042", 3: "org/repo#0", 6: "*", 7: "bad..branch", 8: "issue_comment.created"} {
		invalid := append([]string(nil), args...)
		invalid[i] = bad
		if Run(t.Context(), append(invalid, "init"), io.Discard) == nil || reads.Load() != 0 {
			t.Fatalf("accepted invalid scope %s", bad)
		}
	}
	if err := Run(t.Context(), append(args, "init"), io.Discard); err != nil {
		t.Fatal(err)
	}
	for i, other := range map[int]string{6: "next", 7: "fix/y", 8: "pull_request.closed"} {
		changed := append([]string(nil), args...)
		changed[i] = other
		if Run(t.Context(), append(changed, "run"), io.Discard) == nil || reads.Load() != 1 {
			t.Fatal("rebound watch")
		}
	}
	for step := int32(2); step <= 7; step++ {
		if err := Run(t.Context(), append(args, "run"), io.Discard); err == nil || reads.Load() != step || sends.Load() != 0 {
			t.Fatalf("unsafe feed step %d: %v", step, err)
		}
	}
	for _, sent := range []int{1, 0} {
		var out bytes.Buffer
		err := Run(t.Context(), append(args, "run"), &out)
		if err != nil || out.String() != fmt.Sprintf("{\"after\":15,\"sent\":%d}\n", sent) || sends.Load() != 1 {
			t.Fatalf("restart: %v %s", err, out.String())
		}
	}
}
