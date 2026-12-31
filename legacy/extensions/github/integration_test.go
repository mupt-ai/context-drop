package github_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/github"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/mods"
	"contextdrop.dev/context-drop/legacy/services/server/hires"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/orgtest"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestNestedGitHubModKeepsHireCaller(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	gh := &github.Ext{AgentScope: func(org, who, host, tool string) ([]string, error) {
		if org != "acme" || who != "agent-ops" {
			t.Error("unexpected caller", org, who)
		}
		return []string{"octo/docs"}, nil
	}}
	o := orgtest.NewOrg(t, gh)
	o.RunMods()
	machine := o.Join(&orgtest.FakeMachine{Name: "laptop"})
	inner := `import {mod} from "@contextdrop/mod"
export default mod({name:"reader",description:"Read a PR",can:["github:read"],async run(_,cd){return cd.ext("github").call("read_pr",{repo:"octo/private",pr:1})}})`
	outer := `import {mod} from "@contextdrop/mod"
export default mod({name:"delegate",description:"Call reader",can:["call"],async run(_,cd){return cd.call("reader",{})}})`
	for _, src := range []string{inner, outer} {
		_, err := orgtest.Deploy(t, machine, src)
		requiretest.NoError(t, err)
	}
	// Older installed source still has the original capability in its stored metadata.
	old := strings.Replace(inner, `name:"reader"`, `name:"legacy"`, 1)
	if _, err := o.Server.Mods.Put(t.Context(), "acme", "old", old, mods.Meta{Name: "legacy", Can: []string{"github"}}); err != nil {
		t.Fatal(err)
	}
	oldWriter := strings.NewReplacer(`name:"reader"`, `name:"legacy-write"`, `cd.ext("github").call("read_pr",{repo:"octo/private",pr:1})`, `cd.ext("github").call("comment",{repo:"octo/docs",number:1,body:"hi"})`).Replace(inner)
	if _, err := o.Server.Mods.Put(t.Context(), "acme", "old", oldWriter, mods.Meta{Name: "legacy-write", Can: []string{"github"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := orgtest.Call(machine, "legacy-write", nil); err == nil || !strings.Contains(err.Error(), `needs "github:write"`) {
		t.Fatalf("old Mod grant allowed a write: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hosting, err := o.Server.HostMachine(ctx, "acme", "agent-ops", &orgtest.FakeMachine{Name: "agent-ops"})
	requiretest.NoError(t, err)
	agent := agentapi.Client{Membership: agentapi.Membership{Server: o.Srv.URL, Org: "acme", Machine: "agent-ops", Credential: hosting.Credential}}
	// The machine gets as far as checking the connection. The hire's
	// repo scope refuses the operation first, even when a second mod makes it.
	for _, name := range []string{"reader", "delegate", "legacy"} {
		if _, err := orgtest.Call(machine, name, nil); err == nil || !strings.Contains(err.Error(), "has not connected GitHub") {
			t.Fatalf("machine -> %s: %v", name, err)
		}
		if _, err := orgtest.Call(agent, name, nil); err == nil || !strings.Contains(err.Error(), "outside the attached repositories") {
			t.Fatalf("hire -> %s: %v", name, err)
		}
	}
}

func TestGitHubModWriteBoundary(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("needs Deno")
	}
	p := &hires.Ext{}
	gh := &github.Ext{}
	l := orgtest.NewLab(t, p, gh)
	l.RunMods()
	laptop := l.Add(l.Invite(l.Bob), &orgtest.FakeMachine{Name: "desk"}, agentapi.AcceptOrg).Client
	const writer = `import {mod} from "@contextdrop/mod"
export default mod({name:"writer",description:"comment",can:["github:write"],async run(_,cd){return cd.ext("github").call("comment",{repo:"octo/docs",number:1,body:"hi"})}})`
	const delegate = `import {mod} from "@contextdrop/mod"
export default mod({name:"delegate",description:"delegate",can:["call","github:read"],async run(_,cd){return cd.call("writer",{})}})`
	for _, src := range []string{writer, delegate, strings.NewReplacer(`name:"delegate"`, `name:"chain"`, `"github:read"`, `"github:write"`).Replace(delegate)} {
		_, err := orgtest.Deploy(t, laptop, src)
		requiretest.NoError(t, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hosting, err := l.Server.HostMachine(ctx, "lab", "agent-ops", &orgtest.FakeMachine{Name: "agent-ops"})
	requiretest.NoError(t, err)
	agent := agentapi.Client{Membership: agentapi.Membership{Org: "lab", Server: l.Srv.URL, Machine: "agent-ops", Credential: hosting.Credential}}
	if _, err := orgtest.Deploy(t, agent, writer); err == nil || !strings.Contains(err.Error(), "hires cannot deploy mods") {
		t.Fatalf("a hire deployed a mod: %v", err)
	}
	config := func(repo string, enabled []string) {
		row := map[string]any{"name": "ops", "host": orgtest.Hash(hosting.Credential), "repos": []string{repo}, "enabled_writes": enabled}
		requiretest.NoError(t, l.Server.Store().SaveExtension(hires.Name, "lab", map[string]any{"agents": map[string]any{"ops": row}}))
	}
	direct := func(c agentapi.Client) error {
		return c.Post(ctx, "ext/github/comment", map[string]any{"repo": "octo/docs", "number": 1, "body": "hi"}, nil)
	}
	check := func(err error, want string) {
		t.Helper()
		requiretest.That(t, err != nil && strings.Contains(err.Error(), want), "want %q, got %v", want, err)
	}
	config("octo/docs", nil)
	check(direct(laptop), "require a hire")
	check(direct(agent), "agent GitHub tool")
	for _, c := range []agentapi.Client{agent, laptop} {
		for _, name := range []string{"writer", "chain"} {
			_, err := orgtest.Call(c, name, nil)
			check(err, "has not connected GitHub")
		}
		_, err := orgtest.Call(c, "delegate", nil)
		check(err, `needs "github:write"`)
	}
	config("octo/docs", []string{"github_comment"})
	check(direct(agent), "has not connected GitHub")
	config("octo/else", nil)
	_, err = orgtest.Call(agent, "chain", nil)
	check(err, "outside the attached repositories")
	// A Mod still running for an old hosting must not inherit a replacement agent's grants.
	if err := l.Server.Store().SaveExtension(hires.Name, "lab", map[string]any{"agents": map[string]any{"ops": map[string]any{"name": "ops", "host": "replacement", "repos": []string{"*"}}}}); err != nil {
		t.Fatal(err)
	}
	_, err = orgtest.Call(agent, "writer", nil)
	check(err, "agent GitHub tool")
}

// TestPreMoveBundledGitHubStateUnchanged writes a pre-move bundled SQLite row into extension_state
// sealed with CONTEXT_DROP_TOKEN_KEY, then boots a server with the moved GitHub extension and verifies
// it serves status and uses the unsealed PAT unchanged.
func TestPreMoveBundledGitHubStateUnchanged(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "orgs.db")
	const sealKey = "prod-token-key-fixture"

	store, err := orgserver.OpenStore(dbPath)
	requiretest.NoError(t, err)
	store.SetSealKey(sealKey)
	token, err := store.CreateOrg("acme")
	requiretest.NoError(t, err)
	sealedPAT, err := store.Seal("github_pat_pre_move")
	requiretest.NoError(t, err)
	fixtureJSON := map[string]any{
		"pat_sealed": sealedPAT,
		"Account":    "octocat",
		"By":         "Ada",
	}
	rawFixture, _ := json.Marshal(fixtureJSON)
	if _, err := store.DB().Exec(`INSERT INTO extension_state (name, org, data) VALUES (?, ?, ?)`, "github", "acme", string(rawFixture)); err != nil {
		t.Fatal(err)
	}
	store.Close()

	var gotAuth string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/user/repos" {
			_ = json.NewEncoder(w).Encode([]map[string]any{{"full_name": "octocat/demo"}})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(api.Close)

	reopened, err := orgserver.OpenStore(dbPath)
	requiretest.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetSealKey(sealKey)

	ext := &github.Ext{API: api.URL}
	s := orgserver.New(reopened, "", nil)
	s.Extensions = append(s.Extensions, ext)
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	m, err := agentapi.Join(context.Background(), nil, srv.URL, token, "laptop")
	requiretest.NoError(t, err)
	c := agentapi.Client{Membership: m}
	var st sdk.CommandResponse
	requiretest.NoError(t, c.Post(context.Background(), "extensions/github/command", map[string]any{"command": []string{"status"}}, &st))
	requiretest.Contains(t, st.Steps[0].Text, "is connected to GitHub (octocat")
	var res map[string]any
	if err := c.Post(context.Background(), "ext/github/list", map[string]any{"repo": "octocat/demo"}, &res); err != nil {
		// Even if /repos/octocat/demo returns 404 from our minimal fake, catalog check ran with our PAT.
		_ = err
	}
	requiretest.Equal(t, gotAuth, "Bearer github_pat_pre_move")
}

func TestNewHireGitHubGrants(t *testing.T) {
	p := orgtest.NewAgents(t, "")
	o := orgtest.NewOrg(t, p, &github.Ext{})
	c := o.Join(&orgtest.FakeMachine{Name: "desk"})
	var st hireapi.Status
	requiretest.NoError(t, c.Post(t.Context(), "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right", Repos: []string{"octo/docs"}}, &st))
	var state struct {
		Agents map[string]struct{ Host string }
	}
	orgtest.WaitFor(t, "worker", func() bool {
		_, _ = o.Server.Store().GetExtension(hires.Name, "acme", &state)
		return state.Agents["ops"].Host != ""
	})
	check := func(tool string, want bool) {
		t.Helper()
		repos, err := p.AgentRepoScope("acme", "agent-ops", state.Agents["ops"].Host, tool)
		if (err == nil) != want || want && (len(repos) != 1 || repos[0] != "octo/docs") {
			t.Errorf("%s: want access=%t, got %v %v", tool, want, repos, err)
		}
	}
	for _, tool := range (&github.Ext{}).Manifest().Tools {
		switch tool.Name {
		case "github_list", "github_read_pr", "github_watch_pr", "github_read_issue", "github_list_runs":
			check(tool.Name, true)
		default:
			check(tool.Name, false)
		}
	}
	requiretest.NoError(t, c.Post(t.Context(), "agents/edit", hireapi.Settings{Name: "ops", Allow: []string{"github_read_file", "github_comment"}, Deny: []string{"github_read_pr"}}, nil))
	check("github_read_file", true)
	check("github_comment", true)
	check("github_read_pr", false)
	check("github_read_job_log", false)
}

func TestRepositoryCatalogForConsoleAndLegacyClients(t *testing.T) {
	l := orgtest.NewLab(t, &github.Ext{})
	sum := orgtest.Integration(t, l.Ada, "lab", "github")
	requiretest.Equal(t, sum.ReposEndpoint, "repositories")
	for _, path := range []string{sum.ReposEndpoint, "github/repos"} {
		var catalog sdk.RepoCatalog
		requiretest.Equal(t, l.Ada.Call("GET", path+"?org=lab", true, nil, &catalog), http.StatusOK)
		requiretest.Equal(t, catalog.BaseURL, "https://github.com/")
		requiretest.That(t, !catalog.Connected && len(catalog.Repos) == 0, "unexpected catalog %+v", catalog)
	}
}

func TestHireToolAvailabilityFollowsRepositoryGrants(t *testing.T) {
	l := orgtest.NewLab(t, orgtest.NewAgents(t, ""), &github.Ext{})
	var connection map[string]string
	requiretest.NoError(t, l.Server.Store().UpdateExtension(t.Context(), "github", "lab", &connection, func() error {
		connection = map[string]string{"Account": "octo"}
		return nil
	}))
	var hire struct {
		hireapi.Status
		Unavailable []string `json:"unavailable_tools"`
	}
	requiretest.Equal(t, l.Ada.Call("POST", "agents?org=lab", true, hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right"}, &hire), 201)
	requiretest.Equal(t, slices.Contains(hire.Unavailable, "github_list"), true)
	grant := hireapi.Settings{Repos: []string{"octo/docs"}}
	requiretest.Equal(t, l.Bob.Call("PUT", "agents/ops?org=lab", true, grant, nil), 403)
	hire.Unavailable = nil
	requiretest.Equal(t, l.Ada.Call("PUT", "agents/ops?org=lab", true, grant, &hire), 200)
	requiretest.Equal(t, slices.Contains(hire.Unavailable, "github_list"), false)
	requiretest.Equal(t, slices.Contains(hire.Tools, "github_list"), true)
	requiretest.Equal(t, slices.Contains(hire.Denied, "github_comment"), true)
}
