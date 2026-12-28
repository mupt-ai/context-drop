package orgserver

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
)

func TestRenamePreservesAgentAndRoutes(t *testing.T) {
	o := staffedOrg(t)
	id := o.ops(t)
	ctx := context.Background()
	key := makeKey(t, o.c, "ops", "billing")
	old := o.app(t, "acme", "ops", key.Key)
	status, first := old.send("customer", "request", "ready?")
	if status != http.StatusAccepted {
		t.Fatal(status)
	}
	rename := func(from, to string) error {
		return o.c.Post(ctx, "agents/rename", map[string]string{"name": from, "new_name": to}, nil)
	}
	if err := rename("ops", "triage"); err != nil {
		t.Fatal(err)
	}
	if err := rename("triage", "dispatch"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ops", "triage", "dispatch"} {
		// Every name reaches the same agent at once; the address it goes by follows as its session hears of
		// the rename.
		waitFor(t, name+" to read the agent at its new address", func() bool {
			res, err := o.c.Read(ctx, "agent-"+name, pool.ReadOptions{})
			if err != nil || res.Agent.ID != id {
				t.Fatalf("%s: %+v %v", name, res.Agent, err)
			}
			return res.Agent.Address() == "agent-dispatch"
		})
		app := o.app(t, "acme", name, key.Key)
		if got := replies(app.done("customer", first.Message), first.Message); len(got) != 1 || got[0] != "you said: ready?" {
			t.Fatalf("%s: %v", name, got)
		}
		if err := o.c.Post(ctx, "agents/create", hireapi.Settings{Name: name}, nil); code(err) != "exists" {
			t.Fatalf("reuse %s: %v", name, err)
		}
	}
	waitFor(t, "preferred address in the fleet", func() bool {
		rows, err := o.c.List(ctx, pool.Selector{})
		if err != nil {
			return false
		}
		for _, row := range rows {
			if row.ID == id {
				return row.Address() == "agent-dispatch"
			}
		}
		return false
	})
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: "agent-dispatch"}, Text: "still here"}); err != nil {
		t.Fatal(err)
	}
	said(t, o.c, id, "still here")
	tell(t, o.c, id, "tell agent-triage: loop")
	if got := said(t, o.c, id, "tool message_agent:"); !strings.Contains(got, "that is you") {
		t.Fatalf("message to own alias: %s", got)
	}
	if err := rename("dispatch", "ops"); err != nil {
		t.Fatal(err)
	}
	if err := o.c.Post(ctx, "agents/edit", hireapi.Settings{Name: "dispatch", Machines: []string{"laptop"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := o.c.Post(ctx, "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	var list hireapi.List
	if err := o.c.Post(ctx, "agents/list", map[string]string{"revoke": "triage"}, &list); err != nil || list.RetiredID != id {
		t.Fatalf("revocation target: %q %v", list.RetiredID, err)
	}
	if _, err := o.c.Read(ctx, "agent-triage", pool.ReadOptions{}); code(err) != "not_found" {
		t.Fatal(err)
	}
}

func TestRenamePermissionsAndCollisions(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	ctx := context.Background()
	in := map[string]string{"name": "ops", "new_name": "dispatch"}
	ask, done := asking(t, laptop.Client, func(c pool.Client) error { return c.Post(ctx, "agents/rename", in, nil) })
	if got := decide(l.ada, ask, true); got != 204 {
		t.Fatal(got)
	}
	if err := finished(t, "rename", done); err != nil {
		t.Fatal(err)
	}
	if err := laptop.Post(ctx, "agents/rename", map[string]string{"name": "robbie", "new_name": "mine"}, nil); code(err) != "forbidden" {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		b        *browser
		from, to string
		want     int
	}{
		{l.bob, "dispatch", "other", 403}, {l.ada, "robbie", "other", 403}, {l.bob, "robbie", "ops", 409}, {l.bob, "robbie", "dispatch", 409}, {l.bob, "robbie", "BAD", 400}, {l.bob, "robbie", "helper", 200}, {l.ada, "ops", "stale", 409},
	} {
		if got := tc.b.call("POST", "agents/"+tc.from+"/rename?org=lab", true, map[string]string{"new_name": tc.to}, nil); got != tc.want {
			t.Fatalf("%s to %s: %d", tc.from, tc.to, got)
		}
	}
	if a := consoleAgents(t, l.bob); !a["helper"].CanEdit || a["dispatch"].CanEdit {
		t.Fatal("ownership changed")
	}
}
