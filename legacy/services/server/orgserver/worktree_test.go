package orgserver

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/hires"
)

// The machine that starts a hire's agent in a worktree is told which repositories were picked for the hire.
func TestAWorktreeStartCarriesTheHiresPickedRepositories(t *testing.T) {
	o := newOrg(t, &hires.Ext{})
	allowed := make(chan []string, 1)
	o.joinAs("desk", treeMachine{fakeMachine: &fakeMachine{name: "desk"}, allowed: allowed})
	caller := Caller{"acme", sdk.ToolCaller{Name: "ops", ReplyTo: "agent-ops/pi-00000001", Starts: true, ByName: true}}
	args := json.RawMessage(`{"machine":"desk","name":"Review","harness":"claude","prompt":"Review","worktree":{"detach":"origin/main"}}`)
	for _, test := range []struct{ picked, want []string }{
		{picked: []string{"octo/docs"}, want: []string{"octo/docs"}},
		{picked: nil, want: nil},
		{picked: []string{"*"}, want: nil}, // every repository: nothing to hold the start to
	} {
		if err := o.server.store.SaveExtension(hires.Name, "acme", map[string]any{"agents": map[string]any{"ops": map[string]any{"name": "ops", "session": "pi-00000001", "repos": test.picked}}}); err != nil {
			t.Fatal(err)
		}
		var err error
		waitFor(t, "desk", func() bool {
			_, err = o.server.CallTool(t.Context(), caller, "start_agent", args)
			return code(err) != "offline"
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := <-allowed; !slices.Equal(got, test.want) {
			t.Fatalf("picked %v: the machine was told %v, want %v", test.picked, got, test.want)
		}
	}
}

// treeMachine is a machine that starts and stops agents in worktrees, and refuses a request that lost any of it.
type treeMachine struct {
	*fakeMachine
	allowed chan []string // gets the repositories each start was told, when set
}

func (m treeMachine) Start(_ context.Context, in agentapi.LocalStart) (agentapi.StartResult, error) {
	if in.Worktree == nil || in.Worktree.Detach != "origin/main" || in.Origin == nil {
		return agentapi.StartResult{}, agentapi.Errorf("bad_request", "lost worktree or origin")
	}
	if m.allowed != nil {
		m.allowed <- in.AllowedRepos
	}
	return agentapi.StartResult{ID: "desk/cc-0000000a", WorktreeResult: agentapi.WorktreeResult{Worktree: "/managed/tree", DetachedSHA: "abc"}}, nil
}

func (m treeMachine) Stop(_ context.Context, in agentapi.LocalStop) (agentapi.StopResult, error) {
	if !in.RemoveWorktree || !in.Force || in.ID != "cc-0000000a" || in.Origin == nil {
		return agentapi.StopResult{}, agentapi.Errorf("bad_request", "lost cleanup request")
	}
	return agentapi.StopResult{Stopped: true, WorktreeRemoved: "/managed/tree"}, nil
}

// A hire's worktree tools work through the server and daemon, not just by their JSON schemas.
func TestWorktreeToolsRelayAndReport(t *testing.T) {
	o := newOrg(t)
	o.joinAs("desk", treeMachine{fakeMachine: &fakeMachine{name: "desk"}})
	caller := Caller{"acme", sdk.ToolCaller{Name: "ops", ReplyTo: "agent-ops/pi-00000001", Starts: true, ByName: true}}
	for _, tc := range []struct{ tool, args, want string }{
		{"start_agent", `{"machine":"desk","name":"Review","harness":"claude","prompt":"Review","worktree":{"detach":"origin/main"}}`, "worktree /managed/tree (detached at abc)"},
		{"stop_agent", `{"id":"desk/cc-0000000a","remove_worktree":true,"force":true}`, "Removed worktree /managed/tree."},
	} {
		var text string
		var err error
		waitFor(t, "test daemon", func() bool {
			text, err = o.server.CallTool(t.Context(), caller, tc.tool, json.RawMessage(tc.args))
			return code(err) != "offline"
		})
		if err != nil || !strings.Contains(text, tc.want) {
			t.Fatalf("%s: %s, %v", tc.tool, text, err)
		}
	}
}
