package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/extensions/sdk/remote"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/logintest"
)

func TestBundledApps(t *testing.T) {
	s := startStack(t, false)
	owner := s.signInOwner(t, logintest.Person{ID: "102", Email: "ada@apps.test", Name: "Ada", Verified: true})
	invite := owner.createOrgAndMachineInvite("apps")
	laptop, local := s.joinMachine(t, invite, "laptop", "cc-11111111")
	var second struct{ Token string }
	if st, body := owner.api(http.MethodPost, "invite?org=apps", nil, &second); st != http.StatusCreated {
		t.Fatalf("%d %s", st, body)
	}
	desktop, harness := s.joinMachine(t, second.Token, "desktop", "cc-22222222", "cc-33333333")
	const a, b = "desktop/cc-22222222", "desktop/cc-33333333"
	const change = "PR 42"
	dir := "../examples/communication"
	app := func(t *testing.T, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command("python3", append([]string{filepath.Join(dir, name+".py")}, args...)...)
		cmd.Env = append(laptop.env(), "PATH="+filepath.Dir(laptop.bins.cdrop)+string(os.PathListSeparator)+os.Getenv("PATH"), "PYTHONUTF8=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Run("CLIReview", func(t *testing.T) {
		cli, stderr, err := laptop.run("mods", "base")
		var offline, online any
		if err != nil || json.Unmarshal([]byte(cli), &offline) != nil {
			t.Fatal(err, stderr, cli)
		}
		if err := laptop.poolClient.Post(t.Context(), "mods/base", struct{}{}, &online); err != nil || !reflect.DeepEqual(offline, online) {
			t.Fatal("different discovery", err)
		}
		// The positional alias and the schema-driven CLI must agree.
		alias, stderr, err := laptop.run("ask", a, "Correctness for "+change, "--json")
		if err != nil {
			t.Fatal(err, stderr)
		}
		named, stderr, err := laptop.run("call", "base:ask", "--id", a, "--question", "Correctness for "+change, "--print-json")
		var x, y any
		if err != nil || json.Unmarshal([]byte(alias), &x) != nil || json.Unmarshal([]byte(named), &y) != nil || !reflect.DeepEqual(x, y) {
			t.Fatal(err, stderr, alias, named)
		}
		report := app(t, "review", a, b, a, change)
		want := "Review of PR 42\nCorrectness (" + a + ") — answer to: Correctness for PR 42\nTests (" + b + ") — answer to: Tests for PR 42"
		got := harness.deliveries()
		if report != want || len(got) != 1 || got[0].Text != want {
			t.Fatalf("%q, deliveries %+v", report, got)
		}
	})
	t.Run("HTTPTriage", func(t *testing.T) {
		tracker, err := remote.New(sdk.Manifest{Name: "tracker", Title: "Tracker", Version: "1.0.0", APIVersion: sdk.ManifestAPIVersion, Features: []sdk.Feature{sdk.FeatureCapabilities, sdk.FeatureSummary}, Capabilities: []sdk.CapabilitySpec{{Name: "tracker", Methods: []string{"file"}}}}, remote.WithSecret("test-tracker"))
		if err != nil {
			t.Fatal(err)
		}
		filed := make(chan map[string]string, 1)
		tracker.OnSummary(func(*remote.Context, string) (sdk.Summary, error) {
			return sdk.Summary{Title: "Tracker", Connected: true}, nil
		}).OnCall("file", func(_ *remote.Context, _ sdk.Caller, raw json.RawMessage) (any, error) {
			var req map[string]string
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			filed <- req
			return map[string]string{"queue": req["queue"], "id": "T-7"}, nil
		})
		srv := httptest.NewServer(tracker)
		defer srv.Close()
		if out, stderr, _, err := laptop.runWithOwnerApproval(owner, "extension", "add", srv.URL, "--secret", "test-tracker"); err != nil {
			t.Fatal(err, out, stderr)
		}
		if out, stderr, err := laptop.run("deploy", filepath.Join(dir, "route-issue.ts")); err != nil {
			t.Fatal(err, out, stderr)
		}
		got := app(t, "triage", a, change)
		if got != "PR 42 → checkout (T-7)\nanswer to: Correctness for PR 42" {
			t.Fatal(got)
		}
		select {
		case ticket := <-filed:
			if ticket["queue"] != "checkout" || ticket["finding"] != "answer to: Correctness for PR 42" || ticket["issue"] != change {
				t.Fatal(ticket)
			}
		default:
			t.Fatal("tracker received no issue")
		}
	})
	t.Run("ReplyAndGrant", func(t *testing.T) {
		send := func(c *cdropClient, agent, to, text string) {
			var res struct {
				Output struct{ Results []struct{ Delivered bool } }
			}
			if err := c.poolClient.Post(context.Background(), "mods/base:send/call", map[string]any{"agent": agent, "input": map[string]string{"to": to, "text": text, "agent": "cc-ffffffff"}}, &res); err != nil || len(res.Output.Results) != 1 || !res.Output.Results[0].Delivered {
				t.Fatal(err, res)
			}
		}
		send(laptop, "cc-11111111", a, "question")
		got := harness.deliveries()
		if len(got) == 0 {
			t.Fatal("no delivery")
		}
		route := got[len(got)-1].ReplyTo
		if route != "laptop/cc-11111111" {
			t.Fatal(route)
		}
		send(desktop, "cc-22222222", route, "answer")
		if replies := local.deliveries(); len(replies) != 1 || replies[0].Text != "answer" || replies[0].ReplyTo != a {
			t.Fatal(replies)
		}
		// Calling a deployed helper must not turn call into send either.
		for _, def := range []struct{ name, can, body string }{
			{"helper", `"call","send"`, `cd.call("base:send",{to:"desktop/cc-22222222",text:"forbidden"})`},
			{"denied", `"call"`, `cd.call("base:send",{to:"desktop/cc-22222222",text:"forbidden"})`},
			{"indirect", `"call"`, `cd.call("helper",{})`},
		} {
			path := filepath.Join(t.TempDir(), def.name+".ts")
			source := `import { mod, z } from "@contextdrop/mod"
export default mod({name:"` + def.name + `",description:"Check delivery grants",input:z.object({}),can:[` + def.can + `],async run(_,cd){return ` + def.body + `}})`
			if err := os.WriteFile(path, []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			if out, stderr, err := laptop.run("deploy", path); err != nil {
				t.Fatal(err, out, stderr)
			}
		}
		for _, name := range []string{"denied", "indirect"} {
			if out, stderr, err := laptop.run(name); err == nil || !strings.Contains(stderr, "can list") || len(harness.deliveries()) != len(got) {
				t.Fatal(name, err, out, stderr)
			}
		}

	})
}
