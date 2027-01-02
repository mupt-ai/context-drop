package server_test

import (
	"contextdrop.dev/context-drop/modkit"
	hires "contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/plans"
	"contextdrop.dev/context-drop/sdk"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fixturePlans(t *testing.T, directory bool) *plans.Vault {
	if directory {
		return nil
	}
	root := t.TempDir()
	exe := filepath.Join(root, "adapter")
	const script = `#!/usr/bin/env python3
import sys,json
r=json.load(sys.stdin)
op=r['op']
if op=='providers': out={'providers':[{'id':'fixture','name':'Fixture'}]}
elif op=='start': out={'state':'private','url':'https://fixture.example/device','code':'TEST-1234','interval':1}
elif op=='finish':
 assert r['state']=='private'
 out={'status':'connected','credentials':{'provider':'fixture','accessToken':'synthetic','expiresAt':'2099-01-01T00:00:00Z'},'models':['model1']}
elif op=='complete':
 assert r['model']=='model1' and r['credentials']['accessToken']=='synthetic'
 out={'text':'model reply'}
else:sys.exit(1)
print(json.dumps(out))
`
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "accounts")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	v, err := plans.New(dir, exe, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Close() })
	return v
}

func testSubscriptionWorker(t *testing.T, origin string, call ownerRPC) {
	var start plans.Challenge
	call("hires.planStart", map[string]string{"provider": "fixture", "label": "My plan"}, &start)
	time.Sleep(time.Duration(start.Interval) * time.Second)
	var status plans.Progress
	call("hires.planFinish", map[string]string{"attempt": start.Attempt}, &status)
	var list plans.Catalog
	call("hires.plans", struct{}{}, &list)
	if status.Status != "connected" || len(list.Accounts) != 1 {
		t.Fatal("expected one connected subscription")
	}
	id := list.Accounts[0].ID
	var h hires.Hire
	call("hires.create", hires.CreateInput{Name: "Subscribed", Model: "plan:" + id + ":model1"}, &h)
	var key string
	call("hires.workerKey", hires.ByID{ID: h.ID}, &key)
	client, err := sdk.New(origin, key)
	if err != nil {
		t.Fatal(err)
	}
	agent := client.Invoker(t.Context())
	if _, err := modkit.Invoke[plans.Catalog](agent, "hires.plans", struct{}{}); err == nil {
		t.Fatal("worker read personal accounts")
	}
	claim := func() hires.Work {
		call("hires.send", hires.SendInput{ID: h.ID, Text: "hello"}, new(hires.Turn))
		w, err := hires.Claim(agent, h.ID)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	step := func(w hires.Work) error {
		type reply struct{ Text, Ticket string }
		out, err := modkit.Invoke[reply](agent, "hires.planComplete", map[string]any{"id": h.ID, "lease": w.Lease, "messages": []plans.Message{{Role: "system", Content: "test"}, {Role: "user", Content: "hello"}}})
		for err == nil && out.Ticket != "" {
			out, err = modkit.Invoke[reply](agent, "hires.planComplete", map[string]any{"id": h.ID, "lease": w.Lease, "ticket": out.Ticket})
		}
		if err == nil && out.Text != "model reply" {
			t.Fatal("wrong completion")
		}
		return err
	}
	w := claim()
	for range 5 {
		if err := step(w); err != nil {
			t.Fatal(err)
		}
	}
	if step(w) == nil {
		t.Fatal("model budget exceeded")
	}
	if _, err := hires.Finish(agent, hires.FinishInput{ID: h.ID, Lease: w.Lease, Reply: "done", Memory: "test"}); err != nil {
		t.Fatal(err)
	}
	next := claim()
	if step(w) == nil {
		t.Fatal("stale lease served")
	}
	if err := step(next); err != nil {
		t.Fatal(err)
	}
	call("hires.planRemove", hires.ByID{ID: id}, new(struct{ OK bool }))
	if step(next) == nil {
		t.Fatal("disconnected plan served")
	}
	call("hires.fire", hires.ByID{ID: h.ID}, &h)
}
