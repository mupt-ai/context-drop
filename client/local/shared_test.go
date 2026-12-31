package local

import (
	"context"
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

type machineStub struct{ sent []agentapi.LocalSend }

func (m *machineStub) Agents(context.Context) ([]agentapi.Agent, error) {
	return []agentapi.Agent{
		{ID: "laptop/cc-00000001", Cwd: "/work/app"},
		{ID: "laptop/cc-00000002", Cwd: "/work/app/web"},
		{ID: "laptop/cc-00000003", Cwd: "/work/apple"},
		{ID: "laptop/cc-00000004", Cwd: "/home/me/taxes"},
	}, nil
}

func (m *machineStub) Read(_ context.Context, in agentapi.LocalRead) (agentapi.ReadResult, error) {
	return agentapi.ReadResult{Agent: agentapi.Agent{ID: "laptop/" + in.ID}}, nil
}

func (m *machineStub) Ask(_ context.Context, in agentapi.LocalAsk) (agentapi.AskResult, error) {
	return agentapi.AskResult{ID: in.ID, Answer: "answer"}, nil
}

func (m *machineStub) Seen(_ context.Context, in agentapi.LocalSeen) (agentapi.SeenResult, error) {
	return agentapi.SeenResult{At: make([]int64, len(in.Messages))}, nil
}

func (m *machineStub) Send(_ context.Context, in agentapi.LocalSend) (agentapi.SendResult, error) {
	m.sent = append(m.sent, in)
	return agentapi.SendResult{ID: "laptop/" + in.ID, Delivered: true}, nil
}

func errCode(err error) string {
	var e *agentapi.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestSharedOnlyExposesSharedDirectories(t *testing.T) {
	local := &machineStub{}
	s := Shared{Local: local, Folders: func() []string { return []string{"/work/app/"} }}
	ctx := context.Background()

	list, _ := s.Agents(ctx)
	if len(list) != 2 || list[0].ID != "laptop/cc-00000001" || list[1].ID != "laptop/cc-00000002" {
		t.Fatalf("shared agents = %+v", list)
	}
	if _, err := s.Read(ctx, agentapi.LocalRead{ID: "cc-00000002"}); err != nil {
		t.Fatalf("read a shared agent: %v", err)
	}
	// Outside the shared directory (and a sibling that only shares a prefix) is not found.
	for _, id := range []string{"cc-00000003", "cc-00000004"} {
		if _, err := s.Read(ctx, agentapi.LocalRead{ID: id}); errCode(err) != "not_found" {
			t.Fatalf("read %s: %v", id, err)
		}
		if _, err := s.Send(ctx, agentapi.LocalSend{ID: id, Text: "hi"}); errCode(err) != "not_found" {
			t.Fatalf("send %s: %v", id, err)
		}
	}
	if _, err := s.Send(ctx, agentapi.LocalSend{ID: "cc-00000001", Text: "hi"}); err != nil || len(local.sent) != 1 {
		t.Fatalf("send a shared agent: %v, %v", err, local.sent)
	}
}

// A machine that shares no folder exposes only the agents someone added, each with its subagents.
func TestSharedExposesAddedAgentsWithTheirSubagents(t *testing.T) {
	added := []string{"cc-00000004"}
	s := Shared{Local: subagentStub{&machineStub{}}, Added: func() []string { return added }}
	ctx := context.Background()
	ids := func() string {
		list, _ := s.Agents(ctx)
		var out []string
		for _, a := range list {
			out = append(out, a.ID)
		}
		return strings.Join(out, " ")
	}
	if got := ids(); got != "laptop/cc-00000004 laptop/cc-00000005" {
		t.Fatalf("shared agents = %s", got)
	}
	if _, err := s.Read(ctx, agentapi.LocalRead{ID: "cc-00000005"}); err != nil {
		t.Fatalf("read the subagent of an added agent: %v", err)
	}
	// Not added, and its subagent neither.
	for _, id := range []string{"cc-00000001", "cc-00000006"} {
		if _, err := s.Send(ctx, agentapi.LocalSend{ID: id, Text: "hi"}); errCode(err) != "not_found" {
			t.Fatalf("send %s: %v", id, err)
		}
	}
	// Adding and removing take effect at once, with nothing restarted.
	added = nil
	if got := ids(); got != "" {
		t.Fatalf("after removing it, shared agents = %s", got)
	}
}

// subagentStub is machineStub with a subagent under the agent in taxes, and one under the agent in app.
type subagentStub struct{ *machineStub }

func (m subagentStub) Agents(ctx context.Context) ([]agentapi.Agent, error) {
	list, _ := m.machineStub.Agents(ctx)
	return append(list,
		agentapi.Agent{ID: "laptop/cc-00000005", Role: agentapi.RoleSubagent, Root: "laptop/cc-00000004", Cwd: "/home/me/taxes"},
		agentapi.Agent{ID: "laptop/cc-00000006", Role: agentapi.RoleSubagent, Root: "laptop/cc-00000001", Cwd: "/tmp/scratch"}), nil
}

// A folder shared by hand is asked for every time, so it takes effect at once.
func TestSharedExposesFoldersSharedByHandAtOnce(t *testing.T) {
	var folders []string
	s := Shared{Local: &machineStub{}, Folders: func() []string { return folders }}
	ctx := context.Background()
	if list, _ := s.Agents(ctx); len(list) != 0 {
		t.Fatalf("with no folder shared, agents = %+v", list)
	}
	folders = []string{"/work/app"}
	list, _ := s.Agents(ctx)
	if len(list) != 2 || list[0].ID != "laptop/cc-00000001" || list[1].ID != "laptop/cc-00000002" {
		t.Fatalf("with /work/app shared, agents = %+v", list)
	}
	if by := s.SharedBy(list[0]); by != SharedFolder {
		t.Errorf("shared by %q, want %q", by, SharedFolder)
	}
	folders = nil
	if _, err := s.Read(ctx, agentapi.LocalRead{ID: "cc-00000001"}); errCode(err) != "not_found" {
		t.Fatalf("read after the folder was taken off: %v", err)
	}
}
