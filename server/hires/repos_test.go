package hires

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
)

type fakeRepoHost struct {
	corehost.CoreHost
	connected bool
	tools     []sdk.RegisteredTool
}

func (h *fakeRepoHost) ExtensionTools(_ context.Context, _ string, _ sdk.ToolAudience) []sdk.RegisteredTool {
	out := make([]sdk.RegisteredTool, len(h.tools))
	for i, rt := range h.tools {
		rt.Connected = h.connected
		out[i] = rt
	}
	return out
}

func (h *fakeRepoHost) Sources(context.Context, string, string) []sdk.AgentSource {
	return nil
}
func (h *fakeRepoHost) NormalizeRepo(raw string) (string, error) {
	if !strings.Contains(raw, "/") {
		return "", errors.New("use owner/repo")
	}
	return strings.ToLower(raw), nil
}

func fakeRepoTools() []sdk.RegisteredTool {
	schema := json.RawMessage(`{"type":"object","properties":{"repo":{"type":"string"}}}`)
	return []sdk.RegisteredTool{
		{
			Extension: "git",
			Tool: sdk.ToolSpec{
				Name: "git_list", Description: "List items", InputSchema: schema,
				Audience: []sdk.ToolAudience{sdk.AudienceHires},
				Safe:     true, RequiresRepos: true, HireDefault: true,
			},
		},
		{
			Extension: "git",
			Tool: sdk.ToolSpec{
				Name: "git_read_pr", Description: "Read PR", InputSchema: schema,
				Audience: []sdk.ToolAudience{sdk.AudienceHires},
				Safe:     true, RequiresRepos: true, HireDefault: true,
			},
		},
		{
			Extension: "git",
			Tool: sdk.ToolSpec{
				Name: "git_comment", Description: "Comment", InputSchema: schema,
				Audience:      []sdk.ToolAudience{sdk.AudienceHires},
				DefaultDenied: true, RequiresRepos: true,
			},
		},
	}
}

func TestRepositorySettingsAndToolScope(t *testing.T) {
	h := &fakeRepoHost{connected: false, tools: fakeRepoTools()}
	e := Ext{host: h}
	c := hire{}
	if err := e.apply("org", &c, hireapi.Settings{Repos: []string{"Team/Docs", "team/docs"}}, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Repos, []string{"team/docs"}) {
		t.Fatal(c.Repos)
	}
	// Disconnected repo extension hides its tools even when repos are granted.
	if slices.Contains(e.agentTools(context.Background(), "org", c), "git_list") {
		t.Fatal("git_list exposed while disconnected")
	}
	// Connected repo extension exposes read tools (safe) and hides default-denied writes.
	h.connected = true
	avail := e.agentTools(context.Background(), "org", c)
	if !slices.Contains(avail, "git_list") || !slices.Contains(avail, "git_read_pr") || slices.Contains(avail, "git_comment") {
		t.Fatalf("unexpected tools when connected: %v", avail)
	}
	specs := e.toolsFor(context.Background(), "org", avail)
	for _, s := range specs {
		if s.Name == "git_list" && (!s.Safe || s.Schema == nil) {
			t.Fatalf("git_list spec = %+v", s)
		}
	}
	if err := e.apply("org", &c, hireapi.Settings{}, false); err != nil || len(c.Repos) != 1 {
		t.Fatal(c.Repos)
	}
	if p := systemPrompt("org", c, true); strings.Count(p, "Repositories:") != 1 || !strings.Contains(p, "~/repos/") {
		t.Fatal(p)
	}
	if err := e.apply("org", &c, hireapi.Settings{Repos: []string{"all", "team/docs"}}, false); err == nil {
		t.Fatal("accepted mixed wildcard")
	}
	if err := e.apply("org", &c, hireapi.Settings{Repos: []string{"none"}}, false); err != nil || len(c.Repos) != 0 || e.agentHas(context.Background(), "org", c, "git_list") || strings.Contains(systemPrompt("org", c, false), "Repositories:") {
		t.Fatal(c.Repos, err)
	}
}

func TestDefaultDeniedWriteToolsAndChanges(t *testing.T) {
	ctx := context.Background()
	h := &fakeRepoHost{connected: true, tools: fakeRepoTools()}
	e := Ext{E2BKey: "test", host: h}
	for _, fresh := range []bool{true, false} {
		c := hire{Repos: []string{"*"}, Denied: []string{"bash"}}
		if err := e.apply("org", &c, hireapi.Settings{}, fresh); err != nil {
			t.Fatal(err)
		}
		tool := "git_comment"
		if e.agentHas(ctx, "org", c, tool) || !slices.Contains(e.catalog(ctx, "org").denied(c), tool) {
			t.Fatal(fresh, tool)
		}
		if err := e.apply("org", &c, hireapi.Settings{Allow: []string{tool}}, fresh); err != nil {
			t.Fatal(err)
		}
		if !e.agentHas(ctx, "org", c, tool) || slices.Contains(e.catalog(ctx, "org").denied(c), tool) {
			t.Fatal("not enabled", tool)
		}
		if err := e.apply("org", &c, hireapi.Settings{}, false); err != nil || !e.agentHas(ctx, "org", c, tool) {
			t.Fatal("unrelated edit lost grant")
		}
		if err := e.apply("org", &c, hireapi.Settings{Allow: []string{tool}, Deny: []string{tool}}, false); err != nil || e.agentHas(ctx, "org", c, tool) {
			t.Fatal("deny must win")
		}
		if !slices.Contains(e.catalog(ctx, "org").denied(c), "bash") || !e.agentHas(ctx, "org", c, "git_read_pr") {
			t.Fatal("existing tool settings changed")
		}
	}
}

func TestAppDefaultsSurviveReload(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		h := &fakeRepoHost{tools: fakeRepoTools()}
		h.tools[0].Tool.HireDefault = false
		h.tools[1].Tool.HireDefault = false
		e := Ext{E2BKey: "test", host: h}
		c := hire{Repos: []string{"team/docs"}}
		if err := e.apply("org", &c, hireapi.Settings{Allow: []string{"git_comment"}, Deny: []string{"git_read_pr"}}, fresh); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		// A server from before the change reads the row, checks its old policy,
		// then writes it back without preserving any new fields.
		var old struct {
			Denied        []string `json:"denied"`
			EnabledWrites []string `json:"enabled_writes"`
			Repos         []string `json:"repos"`
			Sandbox       bool     `json:"sandbox"`
		}
		if err := json.Unmarshal(b, &old); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(old.Denied, "git_list") != fresh || !slices.Contains(old.Denied, "git_read_pr") || !slices.Contains(old.EnabledWrites, "git_comment") {
			t.Fatalf("legacy policy: %+v", old)
		}
		b, err = json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		var saved hire
		if err := json.Unmarshal(b, &saved); err != nil {
			t.Fatal(err)
		}
		h.connected = true
		h.tools[0].Tool.HireDefault = true
		next := h.tools[0]
		next.Tool.Name = "git_new"
		h.tools = append(h.tools, next)
		if err := e.apply("org", &saved, hireapi.Settings{People: hireapi.PeopleOwner}, false); err != nil {
			t.Fatal(err)
		}
		for tool, want := range map[string]bool{"git_list": !fresh, "git_new": !fresh, "git_comment": true, "git_read_pr": false, "call_mod": true, "bash": true} {
			if e.agentHas(t.Context(), "org", saved, tool) != want || e.agentPermits(t.Context(), "org", saved, tool) != want {
				t.Errorf("fresh=%t %s: want %t after reload", fresh, tool, want)
			}
		}
	}
}
