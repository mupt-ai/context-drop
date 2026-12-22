package orgserver

import (
	"testing"

	"contextdrop.dev/context-drop/internal/pool"
)

func TestTaskGroupMachines(t *testing.T) {
	o := newOrg(t)
	member := func(machine, id, group string) pool.Agent {
		a := agent(machine, id, "/work/app", pool.RoleMain, "", "2026-11-17T10:00:00Z")
		a.Group = group
		return a
	}
	c := o.join(&fakeMachine{name: "laptop", agents: []pool.Agent{member("laptop", "cc-00000001", "red"), member("laptop", "cc-00000002", "blue")}})
	box := &fakeMachine{name: "devbox", agents: []pool.Agent{member("devbox", "cc-00000003", "red"), member("devbox", "cc-00000004", "blue"), member("devbox", "cc-00000005", "")}}
	o.joinAs("devbox", pool.Shared{Machine: "devbox", Local: box, All: true})
	ctx := t.Context()
	waitFor(t, "both machines", func() bool { l, _ := c.List(ctx, pool.Selector{}); return len(l) == 5 })
	red := pool.WithTask(ctx, pool.AgentScope("red"))
	plain := pool.WithTask(ctx, pool.AgentScope(""))
	l, err := c.List(ctx, pool.Selector{Group: "blue"})
	if err != nil || len(l) != 2 {
		t.Fatalf("blue: %v %v", ids(l), err)
	}
	t.Logf("human / blue: %v", ids(l))
	l, err = c.List(red, pool.Selector{})
	if err != nil || len(l) != 2 || l[0].Group != "red" || l[1].Group != "red" {
		t.Fatalf("red: %v %v", ids(l), err)
	}
	t.Logf("red / list: %v", ids(l))
	for i, a := range box.agents {
		_, r := c.Read(red, a.ID, pool.ReadOptions{})
		_, q := c.Ask(red, pool.AskRequest{ID: a.ID, Question: "status?"})
		out, e := c.Send(red, pool.SendRequest{Target: pool.Selector{ID: a.ID}, Text: "ping"})
		delivered := e == nil && len(out.Results) == 1 && out.Results[0].Delivered
		if (e != nil && code(e) != "not_found") || (r == nil) != (i == 0) || (q == nil) != (i == 0) || delivered != (i == 0) {
			t.Fatalf("%s read=%v ask=%v send=%+v %v", a.ID, r, q, out, e)
		}
		t.Logf("red -> %s : read=%t ask=%t delivered=%t", a.ID, r == nil, q == nil, delivered)
		if _, err := c.Read(plain, a.ID, pool.ReadOptions{}); (err == nil) != (i == 2) {
			t.Fatalf("ungrouped -> %s: %v", a.ID, err)
		}
	}
	out, err := c.Send(red, pool.SendRequest{Agent: "cc-00000001", Target: pool.Selector{All: true}, Text: "all"})
	if err != nil || len(out.Results) != 1 || !out.Results[0].Delivered || box.sentCount() != 2 {
		t.Fatalf("broadcast %+v %v", out, err)
	}
	box.mu.Lock()
	box.agents[0].Group = "blue"
	box.mu.Unlock()
	if _, err := c.Read(red, "devbox/cc-00000003", pool.ReadOptions{}); err == nil {
		t.Fatal("stale membership allowed")
	}
	t.Log("red after reassignment: read denied")
}
