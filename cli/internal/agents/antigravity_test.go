package agents

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func agyConversation(t *testing.T, path string, steps [][]byte, types []int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("create table steps (idx integer primary key, step_type integer, status integer, step_payload blob)"); err != nil {
		t.Fatal(err)
	}
	for i, p := range steps {
		if _, err := db.Exec("insert into steps (idx, step_type, status, step_payload) values (?, ?, 3, ?)", i, types[i], p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAntigravityMessagesReadPromptsRepliesAndToolCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conv.db")
	agyConversation(t, path,
		[][]byte{agyUserStep("list the files"), agyReplyStep("Listing.", "call_9", "run_command", `{"CommandLine":"ls"}`), pbVarintField(1, 7)},
		[]int{14, 15, 132})
	msgs, err := antigravityMessages(context.Background(), path)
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

func TestPbFieldsDistinguishesStringsFromMessages(t *testing.T) {
	if _, ok := pbFields([]byte("plain text")); ok {
		t.Fatal("plain text parsed as a protobuf message")
	}
	if got := pbString(agyUserStep("hi"), 19, 2); got != "hi" {
		t.Fatalf("pbString = %q", got)
	}
}

func TestAntigravityDiscoverFindsHeldPresenceLocks(t *testing.T) {
	home := t.TempDir()
	id := "8ef53423-6559-4963-9e9b-0b1274425706"
	presence := filepath.Join(home, ".gemini", "antigravity-cli", "presence")
	convs := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	for _, d := range []string{presence, convs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// One live lock held by agy, one stale lock nobody holds.
	lock := filepath.Join(presence, id+".lock")
	stale := filepath.Join(presence, "00000000-0000-0000-0000-000000000000.lock")
	for _, p := range []string{lock, stale} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	agyConversation(t, filepath.Join(convs, id+".db"), [][]byte{agyUserStep("hello")}, []int{14})

	env := &Env{
		Home:   home,
		Getenv: func(string) string { return "" },
		Processes: func(context.Context) (map[int]Process, error) {
			return map[int]Process{4242: {PID: 4242, Command: "/usr/local/bin/agy --model dari/routing"}}, nil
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
	if s.NativeID != id || s.PID != 4242 || s.Cwd != "/work/repo" || s.Title != "hello" || s.Status != StatusUnknown {
		t.Fatalf("session = %+v", s)
	}
	if !strings.HasPrefix(s.ID, "ag-") || KindOf(s.ID) != Antigravity {
		t.Fatalf("id = %q", s.ID)
	}
}

func TestAntigravitySendNeedsAPane(t *testing.T) {
	err := antigravityProvider{}.Send(context.Background(), &Env{}, Session{ID: "ag-1"}, "hi", SendOptions{})
	if err == nil || !strings.Contains(err.Error(), "own terminal") {
		t.Fatalf("err = %v", err)
	}
}
