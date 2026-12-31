package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/cloud/cloudtest"
	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

func TestCloudPiLifecycle(t *testing.T) {
	l := newLab(t)
	key := l.makeKeyTo(l.ada, "cloud", canStart).Key
	other := l.makeKeyTo(l.bob, "other", canStart).Key
	read := l.makeKeyTo(l.ada, "read", canRead).Key
	var machine *workMachine
	g := &cloudtest.Guest{Root: t.Context(), Connect: func(child context.Context, m agentapi.Membership, id string, resume bool) {
		if !resume {
			machine = &workMachine{fakeMachine: &fakeMachine{name: m.Machine}, result: agentapi.StartResult{ID: m.Machine + "/" + id}}
			machine.say(id, "before sleep", "after")
		}
		allow := []string{agentapi.StartMine}
		go local.Daemon{Membership: m, Local: local.Shared{Local: machine, All: true, Machine: m.Machine, Accept: agentapi.AcceptOrg, AllowStart: allow}, Accept: agentapi.AcceptOrg, AllowStart: allow, ScanEvery: 20 * time.Millisecond}.Run(child)
	}}
	s := New(l.server.store, "", nil)
	s.cloud.Manager = g
	s.cloud.Grant = func(_ context.Context, org, user, repo string) (map[string]any, error) {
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
	guest := g.Client()
	pi := cloudTestAgent(t, s, "lab", name)
	_, session, _ := agentapi.SplitID(pi)
	desk := &fakeMachine{name: "desk"}
	desk.run(named("Local", "idle", agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", "")))
	// Use the same authenticated daemon protocol a laptop runs.
	membership, err := agentapi.Join(ctx, nil, srv.URL, l.invite(l.ada), "desk")
	if err != nil {
		t.Fatal(err)
	}
	origin := s.originOn(caller{org: "lab", machine: name}, "desk")
	if origin.Owner == "" || origin.Owner != s.store.Owner("lab", "desk") || !agentapi.MayStart([]string{agentapi.StartMine}, "desk", origin) || origin.Human {
		t.Fatalf("wrong guest origin %+v", origin)
	}
	if s.originOn(caller{org: "lab", machine: name}, "unowned").SameOwner {
		t.Fatal("guest matched another owner")
	}
	go local.Daemon{Membership: membership, Local: local.Shared{Local: desk, Machine: "desk", All: true, Accept: agentapi.AcceptMine}, Accept: agentapi.AcceptMine, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	localID := cloudTestAgent(t, s, "lab", "desk")
	hire := &fakeMachine{name: "agent-helper"}
	hire.run(named("Helper", "idle", agent(hire.name, "pi-00000002", "/app", agentapi.RoleMain, "", "")))
	if _, err := s.hostMachine(ctx, "lab", hire.name, hire); err != nil {
		t.Fatal(err)
	}
	hireID := cloudTestAgent(t, s, "lab", hire.name)
	check := func(c agentapi.Client, from, to string) {
		t.Helper()
		res, err := c.Send(ctx, agentapi.SendRequest{Agent: from, To: to, Text: "ping"})
		if err != nil || len(res.Results) != 1 || !res.Results[0].Delivered {
			t.Fatalf("%s to %s: %+v %v", from, to, res, err)
		}
	}
	check(guest, session, localID)
	check(guest, session, hireID)
	check(agentapi.Client{Membership: membership}, "cc-00000001", pi)
	data, _ := json.Marshal(map[string]string{"to": pi, "text": "reply"})
	if _, err := s.toolSend(ctx, Caller{Org: "lab", ToolCaller: sdk.ToolCaller{Name: "helper", ReplyTo: hireID, Sends: []string{"agents"}}}, data); err != nil {
		t.Fatal(err)
	}
	cursor := out["events"].([]any)[0].(map[string]any)["id"].(string)
	g.Sleep()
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
	g.CheckDeleted(t)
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
