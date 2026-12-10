package persistent

import (
	"contextdrop.dev/context-drop/internal/extensions/github"
	"slices"
	"strings"
	"testing"
)

func TestRepositorySettingsAndToolScope(t *testing.T) {
	var e Ext
	c := persistent{}
	if err := e.apply("org", &c, Settings{Repos: []string{"Team/Docs", "team/docs"}}, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Repos, []string{"team/docs"}) {
		t.Fatal(c.Repos)
	}
	for _, n := range github.Reads {
		tool := "github_" + n
		if !c.has(tool) || !isSafe(tool) || toolDefs[tool].Schema == nil || slices.Contains(e.availableTools("org", c), tool) {
			t.Fatal(tool)
		}
	}
	if err := e.apply("org", &c, Settings{}, false); err != nil || len(c.Repos) != 1 {
		t.Fatal(c.Repos)
	}
	if p := systemPrompt("org", c, true); strings.Count(p, "GitHub repositories:") != 1 || !strings.Contains(p, "~/repos/") {
		t.Fatal(p)
	}
	if err := e.apply("org", &c, Settings{Repos: []string{"all", "team/docs"}}, false); err == nil {
		t.Fatal("accepted mixed wildcard")
	}
	if err := e.apply("org", &c, Settings{Repos: []string{"none"}}, false); err != nil || len(c.Repos) != 0 || c.has("github_list") || strings.Contains(systemPrompt("org", c), "GitHub repositories:") {
		t.Fatal(c.Repos, err)
	}
}

func TestGitHubWriteDefaultsAndChanges(t *testing.T) {
	e := Ext{E2BKey: "test"}
	for _, fresh := range []bool{true, false} {
		c := persistent{Repos: []string{"*"}, Denied: []string{"bash"}}
		if err := e.apply("org", &c, Settings{}, fresh); err != nil {
			t.Fatal(err)
		}
		for _, n := range github.Writes {
			tool := "github_" + n
			if c.has(tool) || !slices.Contains(c.deniedTools(), tool) || isSafe(tool) || toolDefs[tool].Schema == nil {
				t.Fatal(fresh, tool)
			}
			if err := e.apply("org", &c, Settings{Allow: []string{tool}}, fresh); err != nil {
				t.Fatal(err)
			}
			if !c.has(tool) || slices.Contains(c.deniedTools(), tool) {
				t.Fatal("not enabled", tool)
			}
			if err := e.apply("org", &c, Settings{}, false); err != nil || !c.has(tool) {
				t.Fatal("unrelated edit lost grant")
			}
			if err := e.apply("org", &c, Settings{Allow: []string{tool}, Deny: []string{tool}}, false); err != nil || c.has(tool) {
				t.Fatal("deny must win")
			}
		}
		if !slices.Contains(c.deniedTools(), "bash") || !c.has("github_read_pr") {
			t.Fatal("existing tool settings changed")
		}
	}
}
