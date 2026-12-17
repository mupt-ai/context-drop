package linear_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/cli"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestLinearIssueCommands(t *testing.T) {
	_, fl, _, c := linearOrg(t)
	home := t.TempDir()
	t.Setenv("CONTEXT_DROP_HOME", home)
	t.Setenv("HOME", home)
	if err := pool.SaveMembership(home, c.Membership); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := cli.NewRootCommand(cli.BuildInfo{})
		cmd.SetArgs(cli.CommandArgs(cmd, append([]string{"linear"}, args...)))
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		t.Logf("cdrop linear %q\n%s", args, out.String())
		return out.String()
	}
	last := func() map[string]any { fl.mu.Lock(); defer fl.mu.Unlock(); return fl.vars[len(fl.vars)-1] }
	if got := run("teams"); !strings.Contains(got, "Engineering") {
		t.Fatal(got)
	}
	if got := run("issues", "deploy", "--team", "ENG", "--state", "Todo", "--label", "Bug", "--project", "Web", "--assignee", "none", "-n", "5"); !strings.Contains(got, "ENG-1") {
		t.Fatal(got)
	}
	filter := last()["filter"].(map[string]any)
	if len(filter) != 6 || filter["or"] == nil || last()["n"] != float64(5) {
		t.Fatal(last())
	}
	got := run("issue", "linear:ENG-1", "--json")
	if !json.Valid([]byte(got)) || !strings.Contains(got, "Flaky deploy") || last()["id"] != "ENG-1" {
		t.Fatal(got)
	}
	got = run("create", "--team", "ENG", "--title", "Flaky deploy", "--priority", "2")
	if !strings.Contains(got, "https://linear.app/acme/issue/ENG-2") || last()["input"].(map[string]any)["teamId"] != "team-1" {
		t.Fatal(got, last())
	}
	run("update", "ENG-1", "--assignee", "me", "--state", "In Progress", "--labels", "Bug")
	in := last()["input"].(map[string]any)
	if len(in) != 3 || in["assigneeId"] != "u-bot" || in["stateId"] != "st-1" || in["labelIds"].([]any)[0] != "label-1" {
		t.Fatal(in)
	}
	run("update", "ENG-1", "--priority", "0", "--description=", "--labels=")
	in = last()["input"].(map[string]any)
	if len(in) != 3 || in["priority"] != float64(0) || in["description"] != "" || len(in["labelIds"].([]any)) != 0 {
		t.Fatal(in)
	}
}
