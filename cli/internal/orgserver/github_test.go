package orgserver

import (
	"context"
	"contextdrop.dev/context-drop/internal/persistent"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions/github"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
)

// A legacy starter would accept the old RPC and ignore the new JSON field.
func TestPickedRepositoriesRequireScopedWorktreeRPC(t *testing.T) {
	p := &persistent.Ext{}
	o := newOrg(t, p)
	o.joinAs("desk", treeMachine{&fakeMachine{name: "desk"}})
	caller := Caller{Org: "acme", Access: AccessSend, Name: "ops", ReplyTo: "agent-ops/pi-00000001", Starts: true, ByName: true}
	args := json.RawMessage(`{"machine":"desk","name":"Review","harness":"claude","prompt":"Review","worktree":{"detach":"origin/main"}}`)
	for _, test := range []struct {
		scope    []string
		accepted bool
	}{{[]string{"octo/docs"}, false}, {nil, true}, {[]string{"*"}, true}} {
		if err := o.server.store.SaveExtension(persistent.Name, "acme", map[string]any{"agents": map[string]any{"ops": map[string]any{"name": "ops", "repos": test.scope}}}); err != nil {
			t.Fatal(err)
		}
		var err error
		waitFor(t, "desk", func() bool {
			_, _, err = o.server.CallTool(t.Context(), caller, "start_agent", args)
			return code(err) != "offline"
		})
		if test.accepted != (err == nil) {
			t.Fatalf("scope %v: %v", test.scope, err)
		}
		if !test.accepted && !strings.Contains(err.Error(), "update cdrop") {
			t.Fatal(err)
		}
	}
}

func TestNestedGitHubModKeepsPersistentCaller(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	gh := &github.Ext{AgentScope: func(org, who, host, tool string) ([]string, error) {
		if org != "acme" || who != "agent-ops" {
			t.Error("unexpected caller", org, who)
		}
		return []string{"octo/docs"}, nil
	}}
	o := newOrg(t, gh)
	o.runMods()
	machine := o.join(&fakeMachine{name: "laptop"})
	inner := `import {mod} from "@contextdrop/mod"
export default mod({name:"reader",description:"Read a PR",can:["github:read"],async run(_,cd){return cd.github.readPr({repo:"octo/private",pr:1})}})`
	outer := `import {mod} from "@contextdrop/mod"
export default mod({name:"delegate",description:"Call reader",can:["call"],async run(_,cd){return cd.call("reader",{})}})`
	for _, src := range []string{inner, outer} {
		if _, err := deploy(t, machine, src); err != nil {
			t.Fatal(err)
		}
	}
	// Older installed source still has the original capability in its stored metadata.
	old := strings.Replace(inner, `name:"reader"`, `name:"legacy"`, 1)
	if _, err := o.server.Mods.Put(t.Context(), "acme", "old", old, mods.Meta{Name: "legacy", Can: []string{"github"}}); err != nil {
		t.Fatal(err)
	}
	oldWriter := strings.NewReplacer(`name:"reader"`, `name:"legacy-write"`, `cd.github.readPr({repo:"octo/private",pr:1})`, `cd.github.comment({repo:"octo/docs",number:1,body:"hi"})`).Replace(inner)
	if _, err := o.server.Mods.Put(t.Context(), "acme", "old", oldWriter, mods.Meta{Name: "legacy-write", Can: []string{"github"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(machine, "legacy-write", nil); err == nil || !strings.Contains(err.Error(), `needs "github:write"`) {
		t.Fatalf("old Mod grant allowed a write: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hosting, err := o.server.hostMachine(ctx, "acme", "agent-ops", &fakeMachine{name: "agent-ops"})
	if err != nil {
		t.Fatal(err)
	}
	agent := pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: "agent-ops", Credential: hosting.Credential}}
	// The machine gets as far as checking the connection. The persistent agent's
	// repo scope refuses the operation first, even when a second mod makes it.
	for _, name := range []string{"reader", "delegate", "legacy"} {
		if _, err := call(machine, name, nil); err == nil || !strings.Contains(err.Error(), "has not connected GitHub") {
			t.Fatalf("machine -> %s: %v", name, err)
		}
		if _, err := call(agent, name, nil); err == nil || !strings.Contains(err.Error(), "outside the attached repositories") {
			t.Fatalf("persistent -> %s: %v", name, err)
		}
	}
}

func TestGitHubModWriteBoundary(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("needs Deno")
	}
	p := &persistent.Ext{}
	gh := &github.Ext{AgentScope: p.GitHubScope}
	l := newLab(t, p, gh)
	l.runMods()
	laptop := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg).Client
	const writer = `import {mod} from "@contextdrop/mod"
export default mod({name:"writer",description:"comment",can:["github:write"],async run(_,cd){return cd.github.comment({repo:"octo/docs",number:1,body:"hi"})}})`
	const delegate = `import {mod} from "@contextdrop/mod"
export default mod({name:"delegate",description:"delegate",can:["call","github:read"],async run(_,cd){return cd.call("writer",{})}})`
	for _, src := range []string{writer, delegate, strings.NewReplacer(`name:"delegate"`, `name:"chain"`, `"github:read"`, `"github:write"`).Replace(delegate)} {
		ask, done := asking(t, laptop, func(c pool.Client) error { _, err := deploy(t, c, src); return err })
		decide(l.ada, ask, true)
		if err := finished(t, "deploy", done); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hosting, err := l.server.hostMachine(ctx, "lab", "agent-ops", &fakeMachine{name: "agent-ops"})
	if err != nil {
		t.Fatal(err)
	}
	agent := pool.Client{Membership: pool.Membership{Org: "lab", Server: l.srv.URL, Machine: "agent-ops", Credential: hosting.Credential}}
	config := func(repo string, enabled []string) {
		row := map[string]any{"name": "ops", "host": hash(hosting.Credential), "repos": []string{repo}, "enabled_writes": enabled}
		if err := l.server.store.SaveExtension(persistent.Name, "lab", map[string]any{"agents": map[string]any{"ops": row}}); err != nil {
			t.Fatal(err)
		}
	}
	direct := func(c pool.Client) error {
		return c.Post(ctx, "github/comment", map[string]any{"repo": "octo/docs", "number": 1, "body": "hi"}, nil)
	}
	check := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
	config("octo/docs", nil)
	check(direct(laptop), "require a persistent agent")
	check(direct(agent), "agent GitHub tool")
	for _, c := range []pool.Client{agent, laptop} {
		for _, name := range []string{"writer", "chain"} {
			_, err := call(c, name, nil)
			check(err, "has not connected GitHub")
		}
		_, err := call(c, "delegate", nil)
		check(err, `needs "github:write"`)
	}
	config("octo/docs", []string{"github_comment"})
	check(direct(agent), "has not connected GitHub")
	config("octo/else", nil)
	_, err = call(agent, "chain", nil)
	check(err, "outside the attached repositories")
	// A Mod still running for an old hosting must not inherit a replacement agent's grants.
	if err := l.server.store.SaveExtension(persistent.Name, "lab", map[string]any{"agents": map[string]any{"ops": map[string]any{"name": "ops", "host": "replacement", "repos": []string{"*"}}}}); err != nil {
		t.Fatal(err)
	}
	_, err = call(agent, "writer", nil)
	check(err, "agent GitHub tool")
	o := withMods(t, &github.Ext{})
	_, err = deploy(t, o.join(&fakeMachine{name: "desk"}), writer)
	check(err, "claim ownership")
}
