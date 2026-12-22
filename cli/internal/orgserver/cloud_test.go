package orgserver

import (
	"context"
	"errors"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

type cloudStub struct {
	*fakeExt
	owner   extensionapi.CloudScope
	agent   extensionapi.CloudAgent
	sent    string
	stopped bool
}

func (p *cloudStub) StartCloud(_ context.Context, a extensionapi.CloudScope, name, prompt string) (extensionapi.CloudAgent, error) {
	p.owner = a
	p.agent = extensionapi.CloudAgent{ID: "demo", Name: name, Status: "idle", Updated: time.Now()}
	return p.agent, nil
}

func (p *cloudStub) ListCloud(_ context.Context, a extensionapi.CloudScope) ([]extensionapi.CloudAgent, error) {
	if a == p.owner {
		return []extensionapi.CloudAgent{p.agent}, nil
	}
	return nil, nil
}

func (p *cloudStub) ReadCloud(_ context.Context, a extensionapi.CloudScope, id string) (extensionapi.CloudAgent, []extensionapi.CloudMessage, error) {
	if p.owner != a {
		return extensionapi.CloudAgent{}, nil, extensionapi.ErrCloudNotFound
	}
	return p.agent, []extensionapi.CloudMessage{{Role: "user", Text: "fix"}, {Role: "assistant", Text: "done"}}, nil
}

func (p *cloudStub) SendCloud(_ context.Context, a extensionapi.CloudScope, id, text string) error {
	p.sent = text
	return nil
}

func (p *cloudStub) StopCloud(_ context.Context, a extensionapi.CloudScope, id string, force bool) error {
	p.stopped = true
	return nil
}

func TestCloudAgentViaOrg(t *testing.T) {
	ctx := context.Background()
	p := &cloudStub{fakeExt: newFakeExt("demo", "Demo")}
	l := newLab(t, p)
	join := func(b *browser, name string) pool.Client {
		m, err := pool.Join(ctx, nil, l.srv.URL, l.invite(b), name)
		if err != nil {
			t.Fatal(err)
		}
		return pool.Client{Membership: m}
	}
	a, b := join(l.ada, "a"), join(l.bob, "b")
	req := pool.StartRequest{Machine: "cloud.demo", Kind: "demo", Name: "Fix Tests", Prompt: "fix"}
	req.Dir = "/src"
	if _, err := a.Start(ctx, req); err == nil {
		t.Fatal("accepted machine flags")
	}
	req.Dir = ""
	r, err := a.Start(ctx, req)
	if err != nil || r.ID != "cloud.demo/demo" || !r.Sent {
		t.Fatal(r, err)
	}
	if _, _, ok := pool.SplitID(r.ID); ok {
		t.Fatal("cloud address is a machine")
	}
	if page, err := a.ListView(ctx, pool.ListQuery{}); err != nil || len(page.Agents) != 1 || page.Agents[0].ID != r.ID {
		t.Fatal(page, err)
	}
	if rows, err := b.List(ctx, pool.Selector{}); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	var perr *pool.Error
	if _, err := b.Read(ctx, r.ID, pool.ReadOptions{}); !errors.As(err, &perr) || perr.Code != "not_found" {
		t.Fatalf("missing: %v", err)
	}
	if read, err := a.Read(ctx, r.ID, pool.ReadOptions{After: "1"}); err != nil || len(read.Entries) != 1 || read.Entries[0].Text != "done" || read.Cursor != "2" {
		t.Fatal(read, err)
	}
	sel := pool.Selector{ID: r.ID}
	if _, err := a.Send(ctx, pool.SendRequest{Target: sel, Text: "test"}); err != nil || p.sent != "test" {
		t.Fatal(err)
	}
	if _, err := a.Stop(ctx, pool.StopRequest{Target: sel}); err != nil || !p.stopped {
		t.Fatal(err)
	}
}
