package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const approvalMenu = `  Would you like to run the following command?

  Reason: Run tests
  $ go test ./...

› 1. Yes, proceed (y)
  2. Yes, and don't ask again for commands that start with go test (p)
  3. No, and tell Codex what to do differently (esc)

  Press enter to confirm or esc to cancel
`

type statusServer struct {
	steerServer
	t      *testing.T
	status string
}

func (f *statusServer) Send(line []byte) error {
	var req struct {
		ID     int
		Method string
		Params map[string]any
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return err
	}
	switch req.Method {
	case "initialize", "initialized":
		return f.steerServer.Send(line)
	case "thread/read":
		if req.Params["threadId"] != "live" || req.Params["includeTurns"] != false {
			f.t.Fatal(req)
		}
		f.answers = append(f.answers, []byte(fmt.Sprintf(`{"id":%d,"result":{"thread":{"status":%s,"preview":%q}}}`, req.ID, f.status, "Would you like to run the following command?")))
	default:
		f.t.Fatalf("unexpected call %s", req.Method)
	}
	return nil
}

func TestCodexApprovalWithoutRolloutEvent(t *testing.T) {
	h := newFakeHost(t)
	h.procs[1] = Process{PID: 1, Command: "codex app-server --managed-daemon"}
	h.procs[2] = Process{PID: 2, Command: "codex resume live", TTY: "ttys001"}
	h.open[h.write(".codex/thread-writer-locks/live.lock", "")] = []int{1}
	path := h.write(".codex/sessions/rollout-live.jsonl", `{"type":"session_meta","payload":{"cwd":"/work"}}
{"type":"event_msg","payload":{"type":"task_started"}}
{"type":"response_item","payload":{"type":"function_call_output","output":"Would you like to run the following command?"}}
{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"go test ./..."}}
`)
	if got, _ := codexStatus(path); got != StatusWorking {
		t.Fatal(got)
	}
	for _, tc := range []struct{ status, want string }{
		{`{"type":"active","activeFlags":[]}`, StatusWorking},
		{`{"type":"active","activeFlags":["waitingOnApproval"]}`, StatusBlocked},
		{`{"type":"active","activeFlags":[]}`, StatusWorking},
		{`{"type":"active","activeFlags":["waitingOnUserInput"]}`, StatusBlocked},
		{`{"type":"idle"}`, StatusIdle},
		{`{"type":"notLoaded"}`, StatusWorking},
	} {
		env := h.env()
		env.CodexServer = func(context.Context, string, string, string) (Dialog, error) {
			return &statusServer{t: t, status: tc.status}, nil
		}
		sessions, err := (codexProvider{}).Discover(t.Context(), env)
		if err != nil || len(sessions) != 1 || sessions[0].Status != tc.want {
			t.Fatalf("%s: got %+v %v, want %s", tc.status, sessions, err, tc.want)
		}
	}
}

func TestCodexApprovalScreen(t *testing.T) {
	for _, tc := range []struct {
		screen string
		want   bool
	}{
		{approvalMenu, true},
		{strings.NewReplacer("› 1.", "  1.", "  3.", "› 3.").Replace(approvalMenu), true},
		{approvalMenu + "\n• Working (esc to interrupt)", false},
		{approvalMenu + "\n› Write tests\n  gpt-6", false},
		{"fmt.Println(\"Would you like to run the following command?\")", false},
		{"Would you like to run the following command?\n 1. Yes, proceed\n 2. No, and tell Codex what to do differently", false},
		{"› 1. Yes, proceed\n 2. No, and tell Codex what to do differently", false},
		{approvalMenu + "\n" + approvalMenu, true},
	} {
		if got := codexApprovalScreen(tc.screen); got != tc.want {
			t.Errorf("got %v for %q", got, tc.screen)
		}
	}
}

func TestCodexRexApprovalClears(t *testing.T) {
	h := newFakeHost(t)
	screen := strings.Replace(approvalMenu, "$ go test ./...", strings.Repeat("wrapped command line\n", 100), 1)
	h.respond = func(args []string) ([]byte, error) {
		if args[1] != "capture" {
			t.Fatalf("unexpected command %v", args)
		}
		return []byte(screen), nil
	}
	for _, want := range []string{StatusBlocked, StatusWorking} {
		sessions := []Session{{Status: StatusWorking, Location: &Location{Mux: MuxRex, Pane: "abc"}}}
		codexLiveStatus(t.Context(), h.env(), nil, sessions)
		if sessions[0].Status != want {
			t.Fatal(sessions)
		}
		screen += "\n• Running go test ./..."
	}
}
