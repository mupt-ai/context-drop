package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/cloudagents"
)

type mockCloud struct {
	duringRead           func()
	starts, sends, stops atomic.Int32
}

func (*mockCloud) Validate(_ context.Context, a cloudagents.Account) error {
	if a.Token != "private-test-token" {
		return errors.New(a.Token)
	}
	return nil
}
func (m *mockCloud) Start(_ context.Context, a cloudagents.Account, in cloudagents.StartRequest) (cloudagents.Session, error) {
	m.starts.Add(1)
	if a.Token != "private-test-token" || in.Repo != "org/repo" || in.Environment != "test" || in.RequestID == "" {
		return cloudagents.Session{}, errors.New(a.Token)
	}
	return cloudagents.Session{ID: "remote", Status: "working"}, nil
}
func (m *mockCloud) Read(_ context.Context, _ cloudagents.Account, id string) (cloudagents.Session, error) {
	if m.duringRead != nil {
		m.duringRead()
	}
	return cloudagents.Session{ID: id, Status: "idle", Transcript: "synthetic reply"}, nil
}
func (m *mockCloud) Send(_ context.Context, _ cloudagents.Account, id, text string) error {
	m.sends.Add(1)
	return nil
}
func (m *mockCloud) Stop(_ context.Context, _ cloudagents.Account, id string) error {
	m.stops.Add(1)
	return nil
}

const cloudInput = `{"cloud":"devin","repo":"org/repo","name":"Test Cloud","prompt":"review"}`

func TestCloudUnion(t *testing.T) {
	_, err := startFields([]byte(`{"machine":"desk","harness":"claude","name":"Task","prompt":"go","cwd":null,"session":null,"launcher":null,"worktree":null,"args":null,"launcher_args":null}`))
	requiretest.NoError(t, err)
	for _, bad := range []string{`"machine":""`, `"harness":null`, `"worktree":{}`, `"args":[]`, `"Cloud":"codex"`, `"cloud":"devin"`, `"cwd":"/"`, `"token":"bad"`, `"session":""`, `"ref":42`, `"environment":null`} {
		if _, err := startFields([]byte(cloudInput[:len(cloudInput)-1] + "," + bad + "}")); err == nil {
			t.Error(bad)
		}
	}
	if _, err := startFields([]byte(`{"machine":"a","harness":"codex","repo":"x/y"}`)); err == nil {
		t.Error("mixed local and cloud")
	}
}

func connectTestCloud(t *testing.T, l lab) *mockCloud {
	t.Helper()
	m := &mockCloud{}
	l.server.devin = m
	l.server.MessagesKept = time.Hour
	input := map[string]any{"cloud": "devin", "token": "private-test-token", "organization": "org", "environment": "test", "repos": []string{"org/repo", "org/other"}}
	var result json.RawMessage
	requiretest.Equal(t, l.ada.call("POST", "cloud-accounts?org=lab", true, input, &result), 200)
	if strings.Contains(string(result), "private-test-token") || !strings.Contains(string(result), `"connected":true`) {
		t.Fatal("expected redacted connection")
	}
	var secret string
	requiretest.NoError(t, l.server.store.db.QueryRow("SELECT secret FROM cloud_accounts").Scan(&secret))
	if strings.Contains(secret, "private-test-token") {
		t.Fatal("plaintext credential")
	}
	requiretest.Equal(t, l.bob.call("GET", "cloud-accounts?org=lab", true, nil, &result), 200)
	if strings.Contains(string(result), "org/repo") {
		t.Fatal("other member saw account")
	}
	return m
}

// Run through a real hire turn with no enrolled machines.
func TestCloudHireLifecycle(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	m := connectTestCloud(t, l)
	var h hireapi.Status
	requiretest.Equal(t, l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "scout", Key: "sk-ant-right", Repos: []string{"org/repo"}}, &h), 201)
	f := accessFixture{lab: l, hire: h, creator: pool.Client{Org: "lab"}}
	denied := f.chat(l.ada, "call start_agent "+strings.Replace(cloudInput, "org/repo", "org/other", 1), "start_agent", 1)
	if m.starts.Load() != 0 || !strings.Contains(denied, "no access") {
		t.Fatal(denied)
	}
	got := f.chat(l.ada, "call start_agent "+cloudInput, "start_agent", 2)
	id := regexp.MustCompile(`cloud/cs-[0-9a-f]{8}`).FindString(got)
	if id == "" || m.starts.Load() != 1 {
		t.Fatal(got)
	}
	requiretest.Contains(t, f.chat(l.ada, `call members {"started_by":"me"}`, "members", 1), id)
	requiretest.Contains(t, f.chat(l.ada, `call read_agent {"id":"`+id+`"}`, "read_agent", 1), "synthetic reply")
	requiretest.Contains(t, f.chat(l.ada, `call send {"to":"`+id+`","text":"continue"}`, "send", 1), "Delivered")
	var st webState
	requiretest.Equal(t, l.ada.call("GET", "state?org=lab", true, nil, &st), 200)
	if st.AgentDMs[id] == "" {
		t.Fatal("missing cloud DM")
	}
	var other json.RawMessage
	requiretest.Equal(t, l.bob.call("GET", "state?org=lab", true, nil, &other), 200)
	if strings.Contains(string(other), id) {
		t.Fatal("session visible to other member")
	}
	read := map[string]string{"id": id}
	requiretest.Equal(t, l.bob.call("POST", "read?org=lab", true, read, nil), 403)
	requiretest.Equal(t, l.ada.call("POST", "read?org=lab", true, read, nil), 200)
	dm := map[string]string{"to": id, "text": "go", "client_id": "0123456789abcdef0123456789abcdef"}
	for range 2 {
		requiretest.Equal(t, l.ada.call("POST", "messages?org=lab", true, dm, nil), 200)
	}
	requiretest.Equal(t, m.sends.Load(), int32(2))
	requiretest.Contains(t, f.chat(l.ada, `call stop_agent {"id":"`+id+`"}`, "stop_agent", 1), "Stopped")
	requiretest.Equal(t, m.stops.Load(), int32(1))
	requiretest.Equal(t, l.ada.call("DELETE", "cloud-accounts?org=lab&cloud=devin", true, nil, nil), 200)
	requiretest.Equal(t, l.ada.call("POST", "read?org=lab", true, read, nil), 403)
}

type mockCloudHire struct{ *hiresExt }

func (*mockCloudHire) CloudRepos(string, string, string, string, string) []string {
	return []string{"*"}
}
func TestCloudDedupe(t *testing.T) {
	l := newLab(t, &mockCloudHire{&hiresExt{newFakeExt("hires", "Hires")}})
	m := connectTestCloud(t, l)
	var user string
	requiretest.NoError(t, l.server.store.db.QueryRow("SELECT user_id FROM cloud_accounts").Scan(&user))
	c := Caller{Org: "lab", ToolCaller: sdk.ToolCaller{Requester: user, Starts: true, Turn: "same", ReplyTo: "agent-ops/pi-00000001"}}
	for range 2 {
		got, err := l.server.toolStartAgent(t.Context(), c, []byte(cloudInput))
		requiretest.NoError(t, err)
		requiretest.Contains(t, got, "cloud/cs-")
	}
	requiretest.Equal(t, m.starts.Load(), int32(1))

	var id string
	requiretest.NoError(t, l.server.store.db.QueryRow("SELECT id FROM cloud_sessions").Scan(&id))
	access := l.server.hireCloud(c, "read_agent")
	m.duringRead = func() {
		_, err := l.server.cloudAction(t.Context(), access, id, "stop", "")
		requiretest.NoError(t, err)
	}
	read, err := l.server.cloudAction(t.Context(), access, id, "read", "")
	requiretest.NoError(t, err)
	requiretest.Equal(t, read.Agent.Status, "stopped")
	requiretest.Equal(t, read.Entries[0].Text, "synthetic reply")
}
