package orgserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// A legacy starter would accept the old RPC and ignore the new JSON field.
func TestPickedRepositoriesRequireScopedWorktreeRPC(t *testing.T) {
	p := &hires.Ext{}
	o := newOrg(t, p)
	o.joinAs("desk", treeMachine{&fakeMachine{name: "desk"}})
	caller := Caller{Org: "acme", Access: AccessSend, Name: "ops", ReplyTo: "agent-ops/pi-00000001", Starts: true, ByName: true}
	args := json.RawMessage(`{"machine":"desk","name":"Review","harness":"claude","prompt":"Review","worktree":{"detach":"origin/main"}}`)
	for _, test := range []struct {
		scope    []string
		accepted bool
	}{{[]string{"octo/docs"}, false}, {nil, true}, {[]string{"*"}, true}} {
		if err := o.server.store.SaveExtension(hires.Name, "acme", map[string]any{"agents": map[string]any{"ops": map[string]any{"name": "ops", "session": "pi-00000001", "repos": test.scope}}}); err != nil {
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

// Exercise both of a hire's worktree tools through the server and daemon, not just their JSON schemas.
type treeMachine struct{ *fakeMachine }

func (m treeMachine) Start(_ context.Context, in pool.LocalStart) (pool.StartResult, error) {
	if in.Worktree == nil || in.Worktree.Detach != "origin/main" || in.Origin == nil {
		return pool.StartResult{}, pool.Errorf("bad_request", "lost worktree or origin")
	}
	return pool.StartResult{ID: "desk/cc-0000000a", WorktreeResult: agents.WorktreeResult{Worktree: "/managed/tree", DetachedSHA: "abc"}}, nil
}
func (m treeMachine) Stop(_ context.Context, in pool.LocalStop) (pool.StopResult, error) {
	if !in.RemoveWorktree || !in.Force || in.ID != "cc-0000000a" || in.Origin == nil {
		return pool.StopResult{}, pool.Errorf("bad_request", "lost cleanup request")
	}
	return pool.StopResult{Stopped: true, WorktreeRemoved: "/managed/tree"}, nil
}
func TestWorktreeToolsRelayAndReport(t *testing.T) {
	o := newOrg(t)
	o.joinAs("desk", treeMachine{&fakeMachine{name: "desk"}})
	caller := Caller{Org: "acme", Access: AccessSend, Name: "ops", ReplyTo: "agent-ops/pi-00000001", Starts: true, ByName: true}
	for _, tc := range []struct{ tool, args, want string }{{"start_agent", `{"machine":"desk","name":"Review","harness":"claude","prompt":"Review","worktree":{"detach":"origin/main"}}`, "worktree /managed/tree (detached at abc)"}, {"stop_agent", `{"id":"desk/cc-0000000a","remove_worktree":true,"force":true}`, "Removed worktree /managed/tree."}} {
		var text string
		var err error
		waitFor(t, "test daemon", func() bool {
			text, _, err = o.server.CallTool(t.Context(), caller, tc.tool, json.RawMessage(tc.args))
			return code(err) != "offline"
		})
		if err != nil || !strings.Contains(text, tc.want) {
			t.Fatalf("%s: %s, %v", tc.tool, text, err)
		}
	}
}
