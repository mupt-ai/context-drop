package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/cloudvm"
)

// guestLab replaces the hypervisor and Pi process. The daemon, websockets,
// database, console and key handlers all run normally.
type guestLab struct {
	mu         sync.Mutex
	root       context.Context
	stop       context.CancelFunc
	machine    *workMachine
	membership pool.Membership
	boot       int
	killed     bool
}

func (g *guestLab) Run(ctx context.Context, id string, f func(context.Context, cloudvm.VM) error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.killed {
		return errors.New("killed")
	}
	return f(ctx, g)
}
func (g *guestLab) Inspect(ctx context.Context, id string, f func(context.Context, cloudvm.VM) error) error {
	return g.Run(ctx, id, f)
}
func (g *guestLab) Fresh() bool                                                   { return g.stop == nil }
func (g *guestLab) Sweep(context.Context, time.Duration, func(string) bool) error { return nil }
func (g *guestLab) Kill(context.Context, string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.killed = true
	if g.stop != nil {
		g.stop()
	}
	return nil
}
func (g *guestLab) Exec(ctx context.Context, argv []string, raw []byte) ([]byte, error) {
	if argv[0] == "/usr/sbin/runuser" {
		return []byte(`{"plan":"fix tests"}`), nil
	}
	var in struct {
		Machine, Server, Org, Token string
		Session                     string `json:"session_id"`
		Resume                      bool
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	id := pool.MakeID(pool.Pi, in.Session)
	if !in.Resume {
		g.machine = &workMachine{fakeMachine: &fakeMachine{name: in.Machine}, result: pool.StartResult{ID: in.Machine + "/" + id}}
		g.machine.say(id, "before sleep", "after")
	} else if g.machine == nil || g.machine.result.ID != in.Machine+"/"+id {
		return nil, errors.New("resume changed identity")
	}
	g.boot++
	child, stop := context.WithCancel(g.root)
	g.stop = stop
	m := pool.Membership{Server: in.Server, Org: in.Org, Machine: in.Machine, Credential: in.Token}
	g.membership = m
	allow := []string{pool.StartMine}
	go local.Daemon{Membership: m, Local: local.Shared{Local: g.machine, All: true, Machine: in.Machine, Accept: pool.AcceptOrg, AllowStart: allow}, Accept: pool.AcceptOrg, AllowStart: allow, ScanEvery: 20 * time.Millisecond}.Run(child)
	return nil, nil
}

func TestCloudPiLifecycle(t *testing.T) {
	l := newLab(t)
	key := l.makeKeyTo(l.ada, "cloud", canStart).Key
	other := l.makeKeyTo(l.bob, "other", canStart).Key
	read := l.makeKeyTo(l.ada, "read", canRead).Key
	g := &guestLab{root: t.Context()}
	s := New(l.server.store, "", nil)
	s.cloud = g
	s.grantCloud = func(_ context.Context, org, user, repo string) (map[string]any, error) {
		if org != "lab" || user == "" || repo != "org/project" {
			return nil, errors.New("denied")
		}
		return map[string]any{"pi": "synthetic"}, nil
	}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	s.PublicURL = srv.URL
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	copyOrg := *l.org
	copyOrg.srv = srv
	copyOrg.server = s
	l.org = &copyOrg
	start := map[string]string{"kind": "agent", "machine": "cloud", "prompt": "fix tests", "repo": "org/project"}
	if status, _, _ := l.do(read, "POST", "/v1/members", start); status != 403 {
		t.Fatal(status)
	}
	start["repo"] = "other/private"
	if status, _, _ := l.do(key, "POST", "/v1/members", start); status != 403 {
		t.Fatal(status)
	}
	start["repo"] = "org/project"
	status, out, _ := l.do(key, "POST", "/v1/members", start)
	if status != 201 {
		t.Fatalf("start %d %v", status, out)
	}
	path := "/v1/members/" + out["id"].(string)
	name := out["agent"].(map[string]any)["machine"].(string)
	if status, out, _ := l.do(key, "GET", path, nil); status != 200 || out["plan"] != "fix tests" {
		t.Fatalf("inspect %d %v", status, out)
	}
	if status, out, _ := l.do(other, "GET", path, nil); status != 200 || out["plan"] != nil {
		t.Fatal(status, out)
	}
	if status, out, _ := l.do(other, "DELETE", path+"?force=true", nil); status != 403 {
		t.Fatal(status, out)
	}
	status, out, _ = l.do(key, "GET", path+"/events", nil)
	if status != 200 {
		t.Fatal(status, out)
	}
	g.mu.Lock()
	guest := pool.Client{Membership: g.membership}
	g.mu.Unlock()
	pi := cloudTestAgent(t, s, "lab", name)
	_, session, _ := pool.SplitID(pi)
	desk := &fakeMachine{name: "desk"}
	desk.run(named("Local", "idle", agent("desk", "cc-00000001", "/app", pool.RoleMain, "", "")))
	// Use the same authenticated daemon protocol a laptop runs.
	membership, err := pool.Join(ctx, nil, srv.URL, l.invite(l.ada), "desk")
	if err != nil {
		t.Fatal(err)
	}
	go local.Daemon{Membership: membership, Local: local.Shared{Local: desk, Machine: "desk", All: true, Accept: pool.AcceptOrg}, Accept: pool.AcceptOrg, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	localID := cloudTestAgent(t, s, "lab", "desk")
	hire := &fakeMachine{name: "agent-helper"}
	hire.run(named("Helper", "idle", agent(hire.name, "pi-00000002", "/app", pool.RoleMain, "", "")))
	if _, err := s.hostMachine(ctx, "lab", hire.name, hire); err != nil {
		t.Fatal(err)
	}
	hireID := cloudTestAgent(t, s, "lab", hire.name)
	check := func(c pool.Client, from, to string) {
		t.Helper()
		res, err := c.Send(ctx, pool.SendRequest{Agent: from, To: to, Text: "ping"})
		if err != nil || len(res.Results) != 1 || !res.Results[0].Delivered {
			t.Fatalf("%s to %s: %+v %v", from, to, res, err)
		}
	}
	check(guest, session, localID)
	check(guest, session, hireID)
	check(pool.Client{Membership: membership}, "cc-00000001", pi)
	data, _ := json.Marshal(map[string]string{"to": pi, "text": "reply"})
	if _, err := s.toolSend(ctx, Caller{Org: "lab", ToolCaller: sdk.ToolCaller{Name: "helper", ReplyTo: hireID, Sends: []string{"agents"}}}, data); err != nil {
		t.Fatal(err)
	}
	cursor := out["events"].([]any)[0].(map[string]any)["id"].(string)
	g.mu.Lock()
	g.stop()
	g.stop = nil
	g.mu.Unlock()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, ok, _ := s.store.Where("lab", name); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not sleep")
		}
	}
	if status, out, _ := l.do(key, "POST", path+"/steer", map[string]string{"text": "continue"}); status != 200 {
		t.Fatal(status, out)
	}
	status, out, _ = l.do(key, "GET", path+"/events?after="+cursor, nil)
	if status != 200 || len(out["events"].([]any)) != 1 {
		t.Fatal(status, out)
	}
	if status, out, _ := l.do(key, "DELETE", path+"?force=true", nil); status != 200 {
		t.Fatal(status, out)
	}
	if status, _, _ := l.do(key, "GET", path, nil); status != 404 {
		t.Fatal(status)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.killed || g.boot != 2 {
		t.Fatal(g.killed, g.boot)
	}
}

func cloudTestAgent(t *testing.T, s *Server, org, name string) string {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		for _, a := range s.agents(org) {
			if a.Machine == name {
				return a.ID
			}
		}
	}
	t.Fatalf("missing agent on %s", name)
	return ""
}
