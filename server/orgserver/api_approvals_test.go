package orgserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/agentapi"
)

// askingMachine is a machine with one prompt up, which an answer takes down.
type askingMachine struct {
	*workMachine
	decided []agentapi.LocalDecide
}

func (m *askingMachine) Approvals(context.Context, agentapi.LocalApprovals) (agentapi.ApprovalsResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := agentapi.ApprovalsResult{}
	if len(m.decided) == 0 {
		out.Approvals = []agentapi.AgentApproval{{Session: "cc-00000001", Asking: "ab12", Prompt: "Bash command\n npm test\nDo you want to proceed?"}}
	}
	return out, nil
}

func (m *askingMachine) Decide(_ context.Context, in agentapi.LocalDecide) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if in.Asking != "ab12" || len(m.decided) > 0 {
		return agentapi.Errorf(agentapi.CodeNotAsking, "it was already answered, or the agent moved on")
	}
	m.decided = append(m.decided, in)
	return nil
}

func TestOnlyAKeyMadeToApproveAnswersAndOnlyOnItsOwnersMachines(t *testing.T) {
	l := newLab(t)
	desk := &askingMachine{workMachine: &workMachine{fakeMachine: &fakeMachine{name: "desk"}}}
	m, err := agentapi.Join(context.Background(), nil, l.srv.URL, l.invite(l.ada), "desk")
	if err != nil {
		t.Fatal(err)
	}
	desk.run(named("Ship it", "blocked", agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", "")))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go local.Daemon{Membership: m, Local: local.Shared{Local: desk, All: true, Machine: "desk", Accept: agentapi.AcceptOrg}, Accept: agentapi.AcceptOrg, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	approver := func(b *browser) Key {
		var k Key
		if code := b.call("POST", "keys?org=lab", true, map[string]any{"label": "approver", "can": canRead, "approve": true}, &k); code != http.StatusCreated || !k.Approve {
			t.Fatalf("make a key that approves: %d, %+v", code, k)
		}
		return k
	}
	k := approver(l.ada)
	agentID := l.idOn(k.Key, "desk")

	checkPrompt := func(b *browser, request bool, want string) {
		t.Helper()
		var out struct {
			Prompt string `json:"prompt"`
		}
		in := map[string]any{"id": "desk/cc-00000001", "prompt": request}
		if code := b.call("POST", "read?org=lab", true, in, &out); code != 200 || out.Prompt != want {
			t.Fatalf("console prompt: %d %q, want %q", code, out.Prompt, want)
		}
	}
	checkPrompt(l.ada, true, "Bash command\n npm test\nDo you want to proceed?")
	checkPrompt(l.ada, false, "")
	checkPrompt(l.bob, true, "")
	without := l.makeKeyTo(l.ada, "all but", canStart).Key
	if status, _, code := l.do(without, "GET", "/v1/approvals", nil); status != http.StatusForbidden || code != "not_allowed" {
		t.Fatalf("a key not made to approve: %d %s", status, code)
	}

	status, out, _ := l.do(k.Key, "GET", "/v1/approvals", nil)
	list, _ := out["approvals"].([]any)
	if status != http.StatusOK || len(list) != 1 {
		t.Fatalf("list: %d %v", status, out)
	}
	id := list[0].(map[string]any)["id"].(string)
	if id != agentID+".ab12" {
		t.Fatalf("approval %s of %s", id, agentID)
	}

	// Someone else in the org sees the agent, and cannot answer for its owner.
	other := approver(l.bob)
	if _, out, _ := l.do(other.Key, "GET", "/v1/approvals", nil); len(out["approvals"].([]any)) != 0 {
		t.Errorf("another person sees %v", out)
	}
	if status, _, code := l.do(other.Key, "POST", "/v1/approvals/"+id+"/answer", map[string]string{"choice": "allow"}); status != http.StatusForbidden || code != "not_allowed" {
		t.Errorf("another person answering: %d %s", status, code)
	}

	if status, _, _ := l.do(k.Key, "POST", "/v1/approvals/"+id+"/answer", map[string]string{"choice": "deny", "reason": "!rm -rf build"}); status != http.StatusBadRequest {
		t.Errorf("a reason that would run a command: %d", status)
	}
	if status, out, _ := l.do(k.Key, "POST", "/v1/approvals/"+id+"/answer", map[string]string{"choice": "deny", "reason": "Not on the shared database"}); status != http.StatusOK || out["status"] != "denied" {
		t.Fatalf("deny: %d %v", status, out)
	}
	if got := desk.decided[0]; got.Allow || got.Reason != "Not on the shared database" || !got.Origin.SameOwner {
		t.Errorf("the machine was told %+v", got)
	}
	if status, _, code := l.do(k.Key, "POST", "/v1/approvals/"+id+"/answer", map[string]string{"choice": "allow"}); status != http.StatusConflict || code != agentapi.CodeNotAsking {
		t.Errorf("answering twice: %d %s", status, code)
	}
	checkPrompt(l.ada, true, "")
}
