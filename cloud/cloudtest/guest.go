// Package cloudtest simulates a guest for the org server integration suite.
package cloudtest

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/cloud/vm"
	"contextdrop.dev/context-drop/core/agentapi"
)

// Guest replaces the hypervisor and Pi process. The daemon, websockets,
// database, console and key handlers all run normally.
type Guest struct {
	mu         sync.Mutex
	Root       context.Context
	Connect    func(context.Context, agentapi.Membership, string, bool)
	id         string
	stop       context.CancelFunc
	membership agentapi.Membership
	boot       int
	killed     bool
}

func (g *Guest) Run(ctx context.Context, id string, f func(context.Context, cloudvm.VM) error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.killed {
		return errors.New("killed")
	}
	return f(ctx, g)
}
func (g *Guest) Inspect(ctx context.Context, id string, f func(context.Context, cloudvm.VM) error) error {
	return g.Run(ctx, id, f)
}
func (g *Guest) Fresh() bool                                                   { return g.stop == nil }
func (g *Guest) Sweep(context.Context, time.Duration, func(string) bool) error { return nil }
func (g *Guest) Kill(context.Context, string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.killed = true
	if g.stop != nil {
		g.stop()
	}
	return nil
}
func (g *Guest) Exec(ctx context.Context, argv []string, raw []byte) ([]byte, error) {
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
	id := agentapi.MakeID(agentapi.Pi, in.Session)
	if !in.Resume {
		g.id = in.Machine + "/" + id
	} else if g.id != in.Machine+"/"+id {
		return nil, errors.New("resume changed identity")
	}
	g.boot++
	child, stop := context.WithCancel(g.Root)
	g.stop = stop
	g.membership = agentapi.Membership{Server: in.Server, Org: in.Org, Machine: in.Machine, Credential: in.Token}
	g.Connect(child, g.membership, id, in.Resume)
	return nil, nil
}
func (g *Guest) Client() agentapi.Client {
	g.mu.Lock()
	defer g.mu.Unlock()
	return agentapi.Client{Membership: g.membership}
}
func (g *Guest) Sleep() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stop()
	g.stop = nil
}
func (g *Guest) CheckDeleted(t *testing.T) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.killed || g.boot != 2 {
		t.Fatal(g.killed, g.boot)
	}
}
