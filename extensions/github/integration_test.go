package github_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/github"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/mods"
	"contextdrop.dev/context-drop/server/hires"
	"contextdrop.dev/context-drop/server/orgserver"
	"contextdrop.dev/context-drop/server/orgserver/orgtest"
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
		if _, err := orgtest.Deploy(t, machine, src); err != nil {
			t.Fatal(err)
		}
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
	if err != nil {
		t.Fatal(err)
	}
	agent := pool.Client{Membership: pool.Membership{Server: o.Srv.URL, Org: "acme", Machine: "agent-ops", Credential: hosting.Credential}}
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
	laptop := l.Add(l.Invite(l.Bob), &orgtest.FakeMachine{Name: "desk"}, pool.AcceptOrg).Client
	const writer = `import {mod} from "@contextdrop/mod"
export default mod({name:"writer",description:"comment",can:["github:write"],async run(_,cd){return cd.ext("github").call("comment",{repo:"octo/docs",number:1,body:"hi"})}})`
	const delegate = `import {mod} from "@contextdrop/mod"
export default mod({name:"delegate",description:"delegate",can:["call","github:read"],async run(_,cd){return cd.call("writer",{})}})`
	for _, src := range []string{writer, delegate, strings.NewReplacer(`name:"delegate"`, `name:"chain"`, `"github:read"`, `"github:write"`).Replace(delegate)} {
		ask, done := orgtest.Asking(t, laptop, func(c pool.Client) error { _, err := orgtest.Deploy(t, c, src); return err })
		orgtest.Decide(l.Ada, ask, true)
		if err := orgtest.Finished(t, "deploy", done); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hosting, err := l.Server.HostMachine(ctx, "lab", "agent-ops", &orgtest.FakeMachine{Name: "agent-ops"})
	if err != nil {
		t.Fatal(err)
	}
	agent := pool.Client{Membership: pool.Membership{Org: "lab", Server: l.Srv.URL, Machine: "agent-ops", Credential: hosting.Credential}}
	config := func(repo string, enabled []string) {
		row := map[string]any{"name": "ops", "host": orgtest.Hash(hosting.Credential), "repos": []string{repo}, "enabled_writes": enabled}
		if err := l.Server.Store().SaveExtension(hires.Name, "lab", map[string]any{"agents": map[string]any{"ops": row}}); err != nil {
			t.Fatal(err)
		}
	}
	direct := func(c pool.Client) error {
		return c.Post(ctx, "ext/github/comment", map[string]any{"repo": "octo/docs", "number": 1, "body": "hi"}, nil)
	}
	check := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
	config("octo/docs", nil)
	check(direct(laptop), "require a hire")
	check(direct(agent), "agent GitHub tool")
	for _, c := range []pool.Client{agent, laptop} {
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
	o := orgtest.WithMods(t, &github.Ext{})
	_, err = orgtest.Deploy(t, o.Join(&orgtest.FakeMachine{Name: "desk"}), writer)
	check(err, "claim ownership")
}

// TestPreMoveBundledGitHubStateUnchanged writes a pre-move bundled SQLite row into extension_state
// sealed with CONTEXT_DROP_TOKEN_KEY, then boots a server with the moved GitHub extension and verifies
// it serves status and uses the unsealed PAT unchanged.
func TestPreMoveBundledGitHubStateUnchanged(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "orgs.db")
	const sealKey = "prod-token-key-fixture"

	store, err := orgserver.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey(sealKey)
	token, err := store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	sealedPAT, err := store.Seal("github_pat_pre_move")
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetSealKey(sealKey)

	ext := &github.Ext{API: api.URL}
	s := orgserver.New(reopened, "", nil)
	s.Extensions = append(s.Extensions, ext)
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	m, err := pool.Join(context.Background(), nil, srv.URL, token, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	c := pool.Client{Membership: m}
	var st sdk.CommandResponse
	if err := c.Post(context.Background(), "extensions/github/command", map[string]any{"command": []string{"status"}}, &st); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Steps[0].Text, "is connected to GitHub (octocat") {
		t.Fatalf("status from pre-move state = %+v, want connected as octocat", st)
	}
	var res map[string]any
	if err := c.Post(context.Background(), "ext/github/list", map[string]any{"repo": "octocat/demo"}, &res); err != nil {
		// Even if /repos/octocat/demo returns 404 from our minimal fake, catalog check ran with our PAT.
		_ = err
	}
	if gotAuth != "Bearer github_pat_pre_move" {
		t.Fatalf("GitHub API auth = %q, want Bearer github_pat_pre_move", gotAuth)
	}
}

func TestNewHireGitHubGrants(t *testing.T) {
	p := orgtest.NewAgents(t, "", "")
	o := orgtest.NewOrg(t, p, &github.Ext{})
	c := o.Join(&orgtest.FakeMachine{Name: "desk"})
	var st hireapi.Status
	if err := c.Post(t.Context(), "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right", Repos: []string{"octo/docs"}}, &st); err != nil {
		t.Fatal(err)
	}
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
	if err := c.Post(t.Context(), "agents/edit", hireapi.Settings{Name: "ops", Allow: []string{"github_read_file", "github_comment"}, Deny: []string{"github_read_pr"}}, nil); err != nil {
		t.Fatal(err)
	}
	check("github_read_file", true)
	check("github_comment", true)
	check("github_read_pr", false)
	check("github_read_job_log", false)
}
