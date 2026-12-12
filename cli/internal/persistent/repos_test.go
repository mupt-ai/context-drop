package persistent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/corehost"
)

type fakeRepoHost struct {
	corehost.CoreHost
	connected bool
	tools     []extension.RegisteredTool
}

func (h *fakeRepoHost) ExtensionTools(_ context.Context, _ string, _ extension.ToolAudience) []extension.RegisteredTool {
	out := make([]extension.RegisteredTool, len(h.tools))
	for i, rt := range h.tools {
		rt.Connected = h.connected
		out[i] = rt
	}
	return out
}

func (h *fakeRepoHost) Sources(context.Context, string, string) []extension.AgentSource { return nil }
func (h *fakeRepoHost) NormalizeRepo(raw string) (string, error) {
	return (&Ext{}).normalizeRepo(raw)
}

func fakeRepoTools() []extension.RegisteredTool {
	schema := json.RawMessage(`{"type":"object","properties":{"repo":{"type":"string"}}}`)
	return []extension.RegisteredTool{
		{
			Extension: "git",
			Tool: extension.ToolSpec{
				Name: "git_list", Description: "List items", InputSchema: schema,
				Audience: []extension.ToolAudience{extension.AudiencePersistent},
				Safe:     true, RequiresRepos: true,
			},
		},
		{
			Extension: "git",
			Tool: extension.ToolSpec{
				Name: "git_read_pr", Description: "Read PR", InputSchema: schema,
				Audience: []extension.ToolAudience{extension.AudiencePersistent},
				Safe:     true, RequiresRepos: true,
			},
		},
		{
			Extension: "git",
			Tool: extension.ToolSpec{
				Name: "git_comment", Description: "Comment", InputSchema: schema,
				Audience:      []extension.ToolAudience{extension.AudiencePersistent},
				DefaultDenied: true, RequiresRepos: true,
			},
		},
	}
}

func TestRepositorySettingsAndToolScope(t *testing.T) {
	h := &fakeRepoHost{connected: false, tools: fakeRepoTools()}
	e := Ext{host: h}
	c := persistent{}
	if err := e.apply("org", &c, Settings{Repos: []string{"Team/Docs", "team/docs"}}, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Repos, []string{"team/docs"}) {
		t.Fatal(c.Repos)
	}
	// Disconnected repo extension hides its tools even when repos are granted.
	if slices.Contains(e.availableTools("org", c), "git_list") {
		t.Fatal("git_list exposed while disconnected")
	}
	// Connected repo extension exposes read tools (safe) and hides default-denied writes.
	h.connected = true
	avail := e.availableTools("org", c)
	if !slices.Contains(avail, "git_list") || !slices.Contains(avail, "git_read_pr") || slices.Contains(avail, "git_comment") {
		t.Fatalf("unexpected tools when connected: %v", avail)
	}
	specs := e.toolsFor(context.Background(), "org", avail)
	for _, s := range specs {
		if s.Name == "git_list" && (!s.Safe || s.Schema == nil) {
			t.Fatalf("git_list spec = %+v", s)
		}
	}
	if err := e.apply("org", &c, Settings{}, false); err != nil || len(c.Repos) != 1 {
		t.Fatal(c.Repos)
	}
	if p := systemPrompt("org", c, true); strings.Count(p, "Repositories:") != 1 || !strings.Contains(p, "~/repos/") {
		t.Fatal(p)
	}
	if err := e.apply("org", &c, Settings{Repos: []string{"all", "team/docs"}}, false); err == nil {
		t.Fatal("accepted mixed wildcard")
	}
	if err := e.apply("org", &c, Settings{Repos: []string{"none"}}, false); err != nil || len(c.Repos) != 0 || e.agentHas(context.Background(), "org", c, "git_list") || strings.Contains(systemPrompt("org", c), "Repositories:") {
		t.Fatal(c.Repos, err)
	}
}

func TestDefaultDeniedWriteToolsAndChanges(t *testing.T) {
	ctx := context.Background()
	h := &fakeRepoHost{connected: true, tools: fakeRepoTools()}
	e := Ext{E2BKey: "test", host: h}
	for _, fresh := range []bool{true, false} {
		c := persistent{Repos: []string{"*"}, Denied: []string{"bash"}}
		if err := e.apply("org", &c, Settings{}, fresh); err != nil {
			t.Fatal(err)
		}
		tool := "git_comment"
		if e.agentHas(ctx, "org", c, tool) || !slices.Contains(e.deniedTools(ctx, "org", c), tool) {
			t.Fatal(fresh, tool)
		}
		if err := e.apply("org", &c, Settings{Allow: []string{tool}}, fresh); err != nil {
			t.Fatal(err)
		}
		if !e.agentHas(ctx, "org", c, tool) || slices.Contains(e.deniedTools(ctx, "org", c), tool) {
			t.Fatal("not enabled", tool)
		}
		if err := e.apply("org", &c, Settings{}, false); err != nil || !e.agentHas(ctx, "org", c, tool) {
			t.Fatal("unrelated edit lost grant")
		}
		if err := e.apply("org", &c, Settings{Allow: []string{tool}, Deny: []string{tool}}, false); err != nil || e.agentHas(ctx, "org", c, tool) {
			t.Fatal("deny must win")
		}
		if !slices.Contains(e.deniedTools(ctx, "org", c), "bash") || !e.agentHas(ctx, "org", c, "git_read_pr") {
			t.Fatal("existing tool settings changed")
		}
	}
}

type sessionRepoHost struct {
	fakeRepoHost
	agent *persistent
}

func (h *sessionRepoHost) Get(_, org string, v any) (bool, error) {
	if org != "acme" {
		return false, nil
	}
	v.(*orgState).Agents = map[string]*persistent{"ops": h.agent}
	return true, nil
}
func TestSessionRepoScope(t *testing.T) {
	h := &sessionRepoHost{fakeRepoHost: fakeRepoHost{connected: true, tools: fakeRepoTools()}}
	e := &Ext{host: h}
	h.agent = &persistent{Name: "ops", Session: "pi-12345678", Host: "new-host", Repos: []string{"octo/docs"}}
	id := h.agent.id("acme")
	if _, err := e.AgentRepoScope("acme", "agent-ops", id, "git_read_pr"); err == nil {
		t.Fatal("session authenticated a caller")
	}
	if got, err := e.SessionRepoScope("acme", id, "git_read_pr"); err != nil || !slices.Equal(got, h.agent.Repos) {
		t.Fatal(got, err)
	}
	if got, err := e.SessionRepoScope("other", id, "git_read_pr"); err != nil || len(got) > 0 {
		t.Fatal("cross-org grant")
	}
	denied := func() {
		t.Helper()
		if got, err := e.SessionRepoScope("acme", id, "git_read_pr"); err != nil || len(got) > 0 {
			t.Fatal("stale grant")
		}
	}
	h.agent.Denied = []string{"git_read_pr"}
	denied()
	h.agent = nil
	denied()
	h.agent = &persistent{Name: "ops", Session: "pi-87654321", Repos: []string{"*"}}
	denied()
}
