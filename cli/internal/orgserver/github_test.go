package orgserver

import (
	"context"
	"contextdrop.dev/context-drop/internal/persistent"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions/github"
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
	gh := &github.Ext{AgentRepos: func(org, who string) ([]string, error) {
		if org != "acme" || who != "agent-ops" {
			t.Error("unexpected caller", org, who)
		}
		return []string{"octo/docs"}, nil
	}}
	o := newOrg(t, gh)
	o.runMods()
	machine := o.join(&fakeMachine{name: "laptop"})
	inner := `import {mod} from "@contextdrop/mod"
export default mod({name:"reader",description:"Read a PR",can:["github"],async run(_,cd){return cd.github.readPr({repo:"octo/private",pr:1})}})`
	outer := `import {mod} from "@contextdrop/mod"
export default mod({name:"delegate",description:"Call reader",can:["call"],async run(_,cd){return cd.call("reader",{})}})`
	for _, src := range []string{inner, outer} {
		if _, err := deploy(t, machine, src); err != nil {
			t.Fatal(err)
		}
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
	for _, name := range []string{"reader", "delegate"} {
		if _, err := call(machine, name, nil); err == nil || !strings.Contains(err.Error(), "has not connected GitHub") {
			t.Fatalf("machine -> %s: %v", name, err)
		}
		if _, err := call(agent, name, nil); err == nil || !strings.Contains(err.Error(), "outside the attached repositories") {
			t.Fatalf("persistent -> %s: %v", name, err)
		}
	}
}
