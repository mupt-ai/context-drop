package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/mcpremote/mcptest"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/logintest"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/workertest"
)

// trackerServer is a remote MCP server behind OAuth, with a tool that reads and one that writes.
func trackerServer(t *testing.T) *mcptest.Server {
	t.Helper()
	s := mcptest.New(
		mcptest.Tool{Name: "list_issues", About: "List issues.", ReadOnly: true,
			Input:  `{"type":"object","properties":{"team":{"type":"string"},"limit":{"type":"integer"}},"required":["team"]}`,
			Output: `{"type":"object","properties":{"issues":{"type":"array","items":{"type":"string"}}},"required":["issues"]}`,
			Answer: func(a map[string]any) (string, any, bool) {
				team, _ := a["team"].(string)
				return team + "-42 Flaky deploy", map[string]any{"issues": []string{team + "-42"}}, false
			}},
		mcptest.Tool{Name: "save_issue", About: "Create or update an issue.", Input: `{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]}`,
			Answer: func(a map[string]any) (string, any, bool) { return "saved ENG-43", nil, false }})
	s.NeedSignIn()
	t.Cleanup(s.Close)
	return s
}

func runScenarioMCP(t *testing.T, s *e2eStack) {
	tracker := trackerServer(t)
	owner := s.signInOwner(t, logintest.Person{ID: "404", Email: "mia@mcp.test", Name: "Mia", Verified: true})
	laptop, _ := s.joinMachine(t, owner.createOrgAndMachineInvite("mcp-org"), "laptop", "cc-44444444")
	agentTools := laptop.startMCP()
	linearTools := func() []string {
		return slices.DeleteFunc(agentTools.listTools(), func(n string) bool { return !strings.HasPrefix(n, "linear_") })
	}

	// 1. The bundled Linear extension is connected, for comments. The MCP server will share its name.
	connect := func(id string) *url.URL {
		t.Helper()
		var out struct{ URL string }
		if st, body := owner.api(http.MethodPost, "connections/"+url.PathEscape(id)+"/connect?org=mcp-org", nil, &out); st != http.StatusOK {
			t.Fatalf("connect %s: %d %s", id, st, body)
		}
		u, err := url.Parse(out.URL)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	at := connect("linear")
	if end, _ := owner.followNoRedirect(at.Query().Get("redirect_uri") + "?" + url.Values{"code": {"c"}, "state": {at.Query().Get("state")}}.Encode()); end.Fragment != "connections/linear=connected" {
		t.Fatalf("connecting Linear ended at %s", end)
	}

	// 2. `cdrop extension add URL` finds an MCP server there, an owner approves it, and the CLI waits while
	// they sign in to it in the browser.
	type ran struct {
		out, stderr, code string
		err               error
	}
	added := make(chan ran, 1)
	go func() {
		out, stderr, code, err := laptop.runWithOwnerApproval(owner, "extension", "add", tracker.Endpoint(), "--name", "linear")
		added <- ran{out, stderr, code, err}
	}()
	poll(t, 15*time.Second, "the server to be added", func() bool {
		_, body := owner.api(http.MethodGet, "state?org=mcp-org", nil, nil)
		return bytes.Contains(body, []byte(`"mcp:linear"`))
	})
	if _, err := laptop.poolClient.List(context.Background(), agentapi.Selector{}); err != nil {
		t.Fatal(err)
	}
	signIn := connect("mcp:linear")
	if signIn.Host != strings.TrimPrefix(tracker.URL, "http://") || signIn.Query().Get("code_challenge_method") != "S256" || signIn.Query().Get("redirect_uri") != s.coreURL+"/ext/oauth/mcp" {
		t.Fatalf("Connect goes to %s", signIn)
	}
	back, _ := owner.followNoRedirect(signIn.String()) // the authorization server approves, and sends the browser back
	end, _ := owner.followNoRedirect(back.String())
	if end.Fragment != "connections/mcp:linear=connected" && end.Fragment != "connections/mcp%3Alinear=connected" {
		t.Fatalf("signing in ended at %s", end)
	}
	if r := <-added; r.err != nil || r.code == "" || !strings.Contains(r.out, "linear_list_issues") || !strings.Contains(r.out, "linear_save_issue") {
		t.Fatalf("cdrop extension add: %v, approval %q\n%s\n%s", r.err, r.code, r.out, r.stderr)
	}

	// 3. Added, its tools are nobody's: not the machines', their agents' or a new hire's.
	if got := linearTools(); len(got) != 0 {
		t.Fatalf("machines were given %v before an owner let them", got)
	}
	direct := func(path string, body any) (int, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, s.coreURL+"/v1/mcp-org/"+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+laptop.membership.Credential)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	routes := []struct {
		path string
		body any
	}{
		{"extensions/tools/linear_list_issues/call", map[string]any{"args": map[string]any{"team": "ENG"}}},
		{"ext/linear/list_issues", map[string]any{"team": "ENG"}},
		{"extensions/linear/command", map[string]any{"command": []string{"list-issues"}, "args": []string{"ENG"}}},
	}
	for _, r := range routes {
		if st, body := direct(r.path, r.body); st < 400 {
			t.Fatalf("a machine called %s before an owner let it: %d %s", r.path, st, body)
		}
	}
	if n := len(tracker.Calls()); n != 0 {
		t.Fatalf("%d calls reached the server", n)
	}

	// 4. A hire calls the tools it was given, and no others.
	hire := func(text string) workertest.WorkerTurn {
		t.Helper()
		seen := len(s.worker.Given())
		if out, stderr, err := laptop.run("send", "agent-ops", "force "+text); err != nil {
			t.Fatalf("cdrop send: %v\n%s\n%s", err, out, stderr)
		}
		var turn workertest.WorkerTurn
		poll(t, 15*time.Second, "the hire's turn", func() bool {
			for _, r := range s.worker.Given()[seen:] {
				if r.Said != "" && strings.HasSuffix(r.Text, text) {
					turn = r
					return true
				}
			}
			return false
		})
		return turn
	}
	if out, stderr, _, err := laptop.runWithOwnerApproval(owner, "hire", "create", "ops", "--e2b-key", "e2b-e2e-test-key", "--allow", "linear:read"); err != nil {
		t.Fatalf("cdrop hire create: %v\n%s\n%s", err, out, stderr)
	}
	turn := hire(`call linear_list_issues {"team":"ENG"}`)
	if !strings.Contains(turn.Said, "ENG-42 Flaky deploy") || !slices.Contains(turn.Tools, "linear_list_issues") || slices.Contains(turn.Tools, "linear_save_issue") {
		t.Fatalf("the hire's read: %q, offered %v", turn.Said, turn.Tools)
	}
	if turn = hire(`call linear_save_issue {"title":"x"}`); !strings.Contains(turn.Said, "you were not given linear_save_issue") {
		t.Fatalf("the hire's write before it was given it: %q", turn.Said)
	}
	if out, stderr, _, err := laptop.runWithOwnerApproval(owner, "hire", "edit", "ops", "--allow", "linear_save_issue"); err != nil {
		t.Fatalf("cdrop hire edit: %v\n%s\n%s", err, out, stderr)
	}
	if turn = hire(`call linear_save_issue {"title":"Fix it"}`); !strings.Contains(turn.Said, "saved ENG-43") {
		t.Fatalf("the hire's write: %q", turn.Said)
	}

	// 5. The access token ends; the next call refreshes it and goes through.
	tracker.Expire()
	if turn = hire(`call linear_list_issues {"team":"OPS"}`); !strings.Contains(turn.Said, "OPS-42") {
		t.Fatalf("a call after the token ended: %q", turn.Said)
	}
	if worked, reused := tracker.Refreshes(); worked != 1 || reused != 0 {
		t.Fatalf("%d refreshes, %d of a spent token; want one", worked, reused)
	}

	// 6. A mod calls it by the server's own names, held to the capability it asked for.
	mod := func(name, body string) {
		t.Helper()
		file := filepath.Join(t.TempDir(), name+".ts")
		src := `import { mod, z } from "@contextdrop/mod"
import type { LinearTools } from "@contextdrop/ext/linear"
export default mod({ name: "` + name + `", description: "Issues", input: z.object({}), can: ["linear:read"],
  async run(_, cd) { ` + body + ` } })
`
		if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, stderr, err := laptop.run("deploy", file); err != nil {
			t.Fatalf("cdrop deploy %s: %v\n%s\n%s", name, err, out, stderr)
		}
	}
	mod("issue-ids", `return (await cd.ext<LinearTools>("linear").call("list_issues", { team: "MOD" })).issues`)
	if out, stderr, err := laptop.run("issue-ids", "--print-json"); err != nil || !strings.Contains(out, "MOD-42") {
		t.Fatalf("the mod: %v\n%s\n%s", err, out, stderr)
	}
	mod("issue-misnamed", `return await cd.ext("linear").call("ListIssues", {})`)
	if out, stderr, err := laptop.run("issue-misnamed"); err == nil || !strings.Contains(out+stderr, `the server calls it "list_issues"`) {
		t.Fatalf("a method under another spelling: %v\n%s\n%s", err, out, stderr)
	}
	mod("issue-maker", `return await cd.ext<LinearTools>("linear").call("save_issue", { title: "no" })`)
	if out, stderr, err := laptop.run("issue-maker"); err == nil || !strings.Contains(out+stderr, "linear:write") {
		t.Fatalf("a mod with only linear:read wrote: %v\n%s\n%s", err, out, stderr)
	}

	// 7. An owner lets machines in: agents get the tools, and people the commands.
	if out, stderr, code, err := laptop.runWithOwnerApproval(owner, "extension", "edit", "linear", "--machines"); err != nil || code == "" {
		t.Fatalf("cdrop extension edit: %v, approval %q\n%s\n%s", err, code, out, stderr)
	}
	if got := linearTools(); !slices.Equal(got, []string{"linear_list_issues", "linear_save_issue"}) {
		t.Fatalf("agents have %v", got)
	}
	if text, failed := agentTools.callTool("linear_list_issues", map[string]any{"team": "MCP"}); failed || !strings.Contains(text, "MCP-42") {
		t.Fatalf("an agent's call: %q", text)
	}
	if out, stderr, err := laptop.run("linear", "list-issues", "CLI", "--limit", "3"); err != nil || !strings.Contains(out, "CLI-42") {
		t.Fatalf("cdrop linear list-issues: %v\n%s\n%s", err, out, stderr)
	}
	calls := tracker.Calls()
	if last := calls[len(calls)-1]; last.Args["limit"] != float64(3) {
		t.Fatalf("the command sent %v", last.Args)
	}
	for _, r := range routes {
		if st, body := direct(r.path, r.body); st != http.StatusOK {
			t.Fatalf("a machine calling %s once let in: %d %s", r.path, st, body)
		}
	}

	// 8. The Linear extension under the same name still comments.
	if _, err := laptop.poolClient.Send(context.Background(), agentapi.SendRequest{To: "linear:ENG-42", Text: "Both at once", Agent: "cc-44444444"}); err != nil {
		t.Fatal(err)
	}
	if got := s.linear.commentBodies(); !strings.Contains(got[len(got)-1], "Both at once") {
		t.Fatalf("Linear got %q", got)
	}

	// 9. Removing it ends its token and takes its tools from everyone, and leaves the extension.
	before := len(tracker.Calls())
	if out, stderr, code, err := laptop.runWithOwnerApproval(owner, "extension", "remove", "linear"); err != nil || code == "" {
		t.Fatalf("cdrop extension remove: %v, approval %q\n%s\n%s", err, code, out, stderr)
	}
	if len(tracker.Revoked()) != 1 {
		t.Fatalf("revoked %v", tracker.Revoked())
	}
	if got := linearTools(); len(got) != 0 {
		t.Fatalf("agents still have %v", got)
	}
	if turn = hire(`call linear_list_issues {"team":"ENG"}`); !strings.Contains(turn.Said, "refused") {
		t.Fatalf("the hire's call after it was removed: %q", turn.Said)
	}
	if n := len(tracker.Calls()); n != before {
		t.Fatal("a call reached the server after it was removed")
	}
	if _, err := laptop.poolClient.Send(context.Background(), agentapi.SendRequest{To: "linear:ENG-42", Text: "Still here", Agent: "cc-44444444"}); err != nil {
		t.Fatal(err)
	}
}
