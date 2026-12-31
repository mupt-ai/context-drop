package agents

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	_ "modernc.org/sqlite"
)

// pbBytes encodes a length-delimited protobuf field.
func pbBytes(num int, data []byte) []byte {
	out := pbVarintEncode(uint64(num)<<3 | 2)
	out = append(out, pbVarintEncode(uint64(len(data)))...)
	return append(out, data...)
}

func pbStr(num int, s string) []byte { return pbBytes(num, []byte(s)) }

func pbVarintField(num int, v uint64) []byte {
	return append(pbVarintEncode(uint64(num)<<3), pbVarintEncode(v)...)
}

func pbVarintEncode(v uint64) []byte {
	var out []byte
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

// agyUserStep is a prompt step: text at 19.2, as Antigravity CLI writes it.
func agyUserStep(text string) []byte {
	return pbBytes(19, pbStr(2, text))
}

// agyReplyStep is a model step: reply text at 20.1 and one tool call at 20.7.
func agyReplyStep(reply, callID, name, args string) []byte {
	call := append(pbStr(1, callID), pbStr(2, name)...)
	call = append(call, pbStr(3, args)...)
	body := append(pbStr(1, reply), pbBytes(7, call)...)
	return pbBytes(20, body)
}

// agyStep is one row of a conversation: the step's type, its state, and what it holds.
type agyStep struct {
	kind, state int
	payload     []byte
}

// The step types and states Antigravity CLI writes, as it numbers them.
const (
	agyUser, agyReply, agyTool = 14, 15, 132
	agyDone, agyWaiting        = 3, 9
)

func agyConversation(t *testing.T, path string, steps ...agyStep) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`create table steps (idx integer primary key, step_type integer, status integer, step_payload blob, metadata blob, error_details blob, step_format integer not null default 0);
		create table trajectory_meta (cascade_id text); insert into trajectory_meta values ('conv');
		create table trajectory_metadata_blob (id text, data blob);
		create table gen_metadata (idx integer primary key, data blob);
		create table executor_metadata (idx integer primary key, data blob)`); err != nil {
		t.Fatal(err)
	}
	for i, st := range steps {
		if _, err := db.Exec("insert into steps (idx, step_type, status, step_payload) values (?, ?, ?, ?)", i, st.kind, st.state, st.payload); err != nil {
			t.Fatal(err)
		}
	}
}

// agyHome is Antigravity CLI's directory with one conversation in it, and, when run is not "", the
// summary Antigravity keeps of that conversation's run.
func agyHome(t *testing.T, id, run string, steps ...agyStep) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), ".gemini", "antigravity-cli")
	for _, d := range []string{"presence", "conversations"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	agyConversation(t, filepath.Join(home, "conversations", id+".db"), steps...)
	db, err := sql.Open("sqlite", filepath.Join(home, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("create table conversation_summaries (conversation_id text primary key, status text)"); err != nil {
		t.Fatal(err)
	}
	if run != "" {
		if _, err := db.Exec("insert into conversation_summaries values (?, ?)", id, run); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func TestAntigravityMessagesReadPromptsRepliesAndToolCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	agyConversation(t, path,
		agyStep{agyUser, agyDone, agyUserStep("list the files")},
		agyStep{agyReply, agyDone, agyReplyStep("Listing.", "call_9", "run_command", `{"CommandLine":"ls"}`)},
		agyStep{agyTool, agyDone, pbVarintField(1, 7)})
	msgs, err := antigravityProvider{}.Transcript(context.Background(), nil, Session{Agent: agentapi.Antigravity, Transcript: path})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range msgs {
		if m.Role == "tool" {
			got = append(got, "tool:"+m.Tool.Name+":"+m.Tool.Input)
		} else {
			got = append(got, m.Role+":"+m.Text)
		}
	}
	want := "user:list the files,assistant:Listing.,tool:run_command:ls"
	if strings.Join(got, ",") != want {
		t.Fatalf("messages = %v, want %s", got, want)
	}
}

func TestAntigravityStatusIsItsRunsStateAndBlockedAtAPrompt(t *testing.T) {
	const running, idle = "CASCADE_RUN_STATUS_RUNNING", "CASCADE_RUN_STATUS_IDLE"
	prompt, reply := agyStep{kind: agyUser, state: agyDone}, agyStep{kind: agyReply, state: agyDone}
	done, asking := agyStep{kind: agyTool, state: agyDone}, agyStep{kind: agyTool, state: agyWaiting}
	for _, tc := range []struct {
		name  string
		run   string
		steps []agyStep
		want  string
	}{
		// Between two steps of a turn none is unfinished: only the run says the turn goes on.
		{"between steps of a turn", running, []agyStep{prompt, reply, done}, agentapi.StatusWorking},
		{"asking to use a tool", running, []agyStep{prompt, reply, asking}, agentapi.StatusBlocked},
		{"a new turn after one that stopped while asking", running, []agyStep{prompt, reply, asking, prompt, reply}, agentapi.StatusWorking},
		{"turn over", idle, []agyStep{prompt, reply, done, reply}, agentapi.StatusIdle},
		{"stopped while asking", idle, []agyStep{prompt, reply, asking}, agentapi.StatusIdle},
		{"no summary yet", "", []agyStep{prompt}, agentapi.StatusUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := agyHome(t, "conv", tc.run, tc.steps...)
			waiting := antigravityWaiting(context.Background(), filepath.Join(home, "conversations", "conv.db"))
			if got := antigravityStatus(context.Background(), home, "conv", waiting); got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAntigravityDiscoverFindsHeldPresenceLocks(t *testing.T) {
	id := "8ef53423-6559-4963-9e9b-0b1274425706"
	agy := agyHome(t, id, "CASCADE_RUN_STATUS_RUNNING", agyStep{agyUser, agyDone, agyUserStep("hello")})
	home, presence := filepath.Dir(filepath.Dir(agy)), filepath.Join(agy, "presence")
	// One live lock held by agy, one stale lock nobody holds.
	lock := filepath.Join(presence, id+".lock")
	stale := filepath.Join(presence, "00000000-0000-0000-0000-000000000000.lock")
	for _, p := range []string{lock, stale} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	env := &Env{
		Home:   home,
		Getenv: func(string) string { return "" },
		Processes: func(context.Context) (map[int]Process, error) {
			return map[int]Process{4242: {PID: 4242, Command: "/usr/local/bin/agy --model provider/routing"}}, nil
		},
		OpenFiles: func(_ context.Context, paths []string) (map[string][]int, error) {
			return map[string][]int{lock: {4242}}, nil
		},
		Cwds: func(_ context.Context, pids []int) (map[int]string, error) {
			return map[int]string{4242: "/work/repo"}, nil
		},
		Run: func(context.Context, []byte, string, ...string) ([]byte, error) { return nil, os.ErrNotExist },
	}
	sessions, err := antigravityProvider{}.Discover(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions = %+v", sessions)
	}
	s := sessions[0]
	if s.NativeID != id || s.PID != 4242 || s.Cwd != "/work/repo" || s.Title != "hello" || s.Status != agentapi.StatusWorking {
		t.Fatalf("session = %+v", s)
	}
	if !strings.HasPrefix(s.ID, "ag-") || agentapi.KindOf(s.ID) != agentapi.Antigravity {
		t.Fatalf("id = %q", s.ID)
	}
}

// A message is submitted, then sent on at once instead of waiting for the turn
// to end; an agent at a permission prompt is not typed into at all.
func TestAntigravitySendTakesTheMessageMidTurn(t *testing.T) {
	h := newFakeHost(t)
	pane := &Location{Mux: agentapi.MuxTmux, Pane: "%4"}
	if _, err := (antigravityProvider{}).Send(context.Background(), h.env(), Session{ID: "ag-1", Status: agentapi.StatusWorking, Location: pane}, "hi", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, cmd := range h.commands {
		keys = append(keys, cmd[1]+" "+cmd[len(cmd)-1])
	}
	if strings.Join(keys, ", ") != "load-buffer -, paste-buffer %4, send-keys Enter, send-keys M-m" || h.stdin[0] != "hi" {
		t.Fatalf("keys = %q, pasted %q", keys, h.stdin[0])
	}

	h.commands = nil
	_, err := antigravityProvider{}.Send(context.Background(), h.env(), Session{ID: "ag-1", Status: agentapi.StatusBlocked, Location: pane}, "1", SendOptions{})
	if err == nil || len(h.commands) != 0 {
		t.Fatalf("typed %q into a permission prompt (err %v)", h.commands, err)
	}
}

func TestAntigravitySendNeedsAPane(t *testing.T) {
	_, err := antigravityProvider{}.Send(context.Background(), &Env{}, Session{ID: "ag-1"}, "hi", SendOptions{})
	if err == nil || !strings.Contains(err.Error(), "own terminal") {
		t.Fatalf("err = %v", err)
	}
}
