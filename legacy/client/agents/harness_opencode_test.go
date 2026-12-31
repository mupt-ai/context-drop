package agents

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenCodeLiveRuleAndSend(t *testing.T) {
	h := newFakeHost(t)
	clientStart := time.Now().Add(-10 * time.Minute)
	h.procs[1] = Process{PID: 1, Command: "/Users/x/.opencode/bin/opencode serve --service"}
	h.procs[2] = Process{PID: 2, TTY: "/dev/ttys013", Command: "opencode", Start: clientStart}
	dir := t.TempDir()
	h.cwds[2] = dir
	ms := func(t time.Time) int64 { return t.UnixMilli() }
	h.respond = func(args []string) ([]byte, error) {
		path := args[3]
		switch {
		case path == "/api/session/active":
			return []byte(`{"data":{"ses_busy":{"type":"running"}}}`), nil
		case strings.HasPrefix(path, "/api/session?") && strings.Contains(path, "parentID=ses_viewed"):
			return []byte(fmt.Sprintf(`{"data":[{"id":"ses_child","parentID":"ses_viewed","time":{"created":%d,"updated":%d},"location":{"directory":%q}}]}`,
				ms(clientStart), ms(time.Now()), dir)), nil
		case strings.HasPrefix(path, "/api/session?") && strings.Contains(path, "parentID="):
			return []byte(`{"data":[]}`), nil
		case strings.HasPrefix(path, "/api/session?"):
			return []byte(fmt.Sprintf(`{"data":[
				{"id":"ses_viewed","title":"Viewed","time":{"created":1,"updated":%[1]d,"viewed":%[1]d},"location":{"directory":%[3]q}},
				{"id":"ses_stale","time":{"created":1,"updated":%[2]d,"viewed":%[2]d},"location":{"directory":%[3]q}},
				{"id":"ses_busy","time":{"created":1,"updated":1},"location":{"directory":"/elsewhere"}}
			]}`, ms(time.Now()), ms(clientStart.Add(-time.Hour)), dir)), nil
		case strings.HasSuffix(path, "/prompt"):
			return []byte(`{"data":{}}`), nil
		case strings.HasPrefix(path, "/api/session/ses_viewed/message"): // newest first
			return []byte(`{"data":[
				{"type":"assistant","time":{"created":3},"content":[
					{"type":"text","text":"Looking."},
					{"type":"tool","name":"read","state":{"status":"error","input":{"path":"app/v1.py"},"error":{"message":"File not found: app/v1.py"}}},
					{"type":"tool","name":"glob","state":{"status":"completed","input":{"pattern":"**/Dockerfile*","path":"/w"},"content":[{"type":"text","text":"/w/Dockerfile"}]}},
					{"type":"tool","name":"bash","state":{"status":"running","input":{"command":"make build"}}},
					{"type":"reasoning","text":"thinking"}]},
				{"type":"idle","time":{"created":2}},
				{"type":"user","time":{"created":1},"text":"where is the API built?"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
	env := h.env()
	env.Getenv = func(key string) string {
		if key == "CONTEXT_DROP_OPENCODE_BIN" {
			return "opencode-test"
		}
		return ""
	}
	idx := Discover(context.Background(), env, []Provider{openCodeProvider{}})
	if len(idx.Warnings) > 0 {
		t.Fatal(idx.Warnings)
	}
	var ids []string
	for _, s := range idx.Sessions {
		ids = append(ids, s.NativeID+":"+s.Status)
	}
	if strings.Join(ids, ",") != "ses_busy:working,ses_viewed:idle,ses_child:idle" {
		t.Fatalf("live = %v", ids)
	}
	viewed, _ := idx.Resolve("ses_viewed")
	msgs, err := openCodeProvider{}.Transcript(context.Background(), env, viewed)
	want := []string{"user:where is the API built?", "assistant:Looking.", "tool:read|app/v1.py|File not found: app/v1.py|true",
		"tool:glob|**/Dockerfile*|/w/Dockerfile|false", "tool:bash|make build||false"}
	if got := renderMessages(msgs); err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript (%v) =\n%s", err, strings.Join(got, "\n"))
	}
	// Every message steers. ses_viewed's newest message is a turn still under way
	// although the service runs nothing: a standalone OpenCode is running it, so
	// the service must leave the message for that turn to take, not run it itself.
	for id, want := range map[string]string{
		"ses_child":  `{"delivery":"steer","text":"check logs"}`,
		"ses_busy":   `{"delivery":"steer","text":"check logs"}`,
		"ses_viewed": `{"delivery":"steer","resume":false,"text":"check logs"}`,
	} {
		s, _ := idx.Resolve(id)
		if _, _, err := Send(context.Background(), env, Providers(), idx, s, "check logs", SendOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(h.commands[len(h.commands)-1], " "); got != "opencode-test api POST /api/session/"+id+"/prompt -d "+want {
			t.Errorf("prompt = %q", got)
		}
	}
}

// The daemon runs with the PATH it was installed with, which often lacks ~/.opencode/bin, where
// OpenCode's installer puts the command. It runs the service's own executable then, or the installer's.
func TestOpenCodeIsFoundOffThePath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	sessions := func(h *fakeHost) []string {
		h.respond = func(args []string) ([]byte, error) {
			switch path := args[3]; {
			case path == "/api/session/active":
				return []byte(`{"data":{"ses_busy":{"type":"running"}}}`), nil
			case strings.Contains(path, "parentID="):
				return []byte(`{"data":[]}`), nil
			case strings.HasPrefix(path, "/api/session?"):
				return []byte(`{"data":[{"id":"ses_busy","time":{"created":1,"updated":1},"location":{"directory":"/w"}}]}`), nil
			}
			return nil, fmt.Errorf("unexpected %v", args)
		}
		var ids []string
		for _, s := range Discover(context.Background(), h.env(), []Provider{openCodeProvider{}}).Sessions {
			ids = append(ids, s.NativeID)
		}
		return ids
	}

	h := newFakeHost(t)
	h.procs[1] = Process{PID: 1, Command: "/Users/x/.opencode/bin/opencode serve --service"}
	if got := sessions(h); strings.Join(got, ",") != "ses_busy" {
		t.Fatalf("sessions = %v", got)
	}
	if got := h.commands[0][0]; got != "/Users/x/.opencode/bin/opencode" {
		t.Fatalf("ran %q", got)
	}

	// A service started by name: the installer's command.
	h = newFakeHost(t)
	h.procs[1] = Process{PID: 1, Command: "opencode serve --service"}
	installed := filepath.Join(h.home, ".opencode", "bin", "opencode")
	os.MkdirAll(filepath.Dir(installed), 0o755)
	os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o755)
	if got := sessions(h); strings.Join(got, ",") != "ses_busy" || h.commands[0][0] != installed {
		t.Fatalf("sessions = %v, ran %v", got, h.commands)
	}

	// Neither: nothing is run.
	h = newFakeHost(t)
	h.procs[1] = Process{PID: 1, Command: "opencode serve --service"}
	if got := sessions(h); len(got) != 0 || len(h.commands) != 0 {
		t.Fatalf("sessions = %v, ran %v", got, h.commands)
	}
}

func TestOpenCodeNeverStartsTheService(t *testing.T) {
	h := newFakeHost(t)
	h.procs[2] = Process{PID: 2, Command: "opencode"}
	idx := Discover(context.Background(), h.env(), []Provider{openCodeProvider{}})
	if len(idx.Sessions) != 0 || len(h.commands) != 0 {
		t.Fatalf("sessions = %v commands = %v", idx.Sessions, h.commands)
	}
}
