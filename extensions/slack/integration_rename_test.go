package slack_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/require"
)

type renamed struct{ Name, Agent, Apps string }

func renameAgent(t *testing.T, c pool.Client, from, to string) renamed {
	t.Helper()
	var out renamed
	require.NoError(t, c.Post(context.Background(), "agents/rename", map[string]string{"name": from, "new_name": to}, &out))
	return out
}

// botNames are the org's bots' names, by app ID.
func botNames(t *testing.T, c pool.Client) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, b := range bots(t, c, slack.BotsRequest{Op: "list"}).Bots {
		out[b.AppID] = b.Name
	}
	return out
}

// updatedSince are the apps.manifest.update calls after the first n.
func (f *fakeSlack) updatedSince(n int) []map[string]any { return f.called("apps.manifest.update")[n:] }

func (f *fakeSlack) refuseUpdates(on bool) {
	f.mu.Lock()
	f.stuck = on
	f.mu.Unlock()
}

// A hire's own bot, named for it, takes its new name in Slack when the agent is renamed. Its
// other bots, another agent's, and the org's own app are left as they are.
func TestRenamingAHireRenamesItsOwnSlackBot(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	require.NoError(t, o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil))
	own := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "ops", Agent: "agent-ops"}).Bots[0]
	chosen := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Night Desk", Agent: "agent-ops"}).Bots[0]
	other := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops Laptop", Agent: "cc-00000001"}).Bots[0]
	before := len(o.slack.called("apps.manifest.update"))

	got := renameAgent(t, o.c, "ops", "dispatch")
	require.That(t, got.Name == "dispatch" && got.Agent == ops && got.Apps == "", "rename answered %+v", got)
	upd := o.slack.updatedSince(before)
	if len(upd) != 1 || upd[0]["app_id"] != own.AppID || !strings.Contains(upd[0]["manifest"].(string), `"name":"dispatch"`) {
		t.Fatalf("Slack was asked %v, want only %s renamed to dispatch", upd, own.AppID)
	}
	names := botNames(t, o.c)
	require.That(t, names[own.AppID] == "dispatch" && names[chosen.AppID] == "Night Desk" && names[other.AppID] == "Ops Laptop", "bots are now %v", names)
}

// When Slack refuses, the agent is renamed all the same and the answer says its bot kept its old name. A
// later rename gives the bot the name the agent has then, from any name the agent went by.
func TestASlackRefusalLeavesTheAgentRenamedWithAWarning(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	require.NoError(t, o.c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil))
	own := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "ops", Agent: "agent-ops"}).Bots[0]

	o.slack.refuseUpdates(true)
	got := renameAgent(t, o.c, "ops", "dispatch")
	if got.Name != "dispatch" || !strings.Contains(got.Apps, "its Slack bot is still called ops") || !strings.Contains(got.Apps, "invalid_manifest") {
		t.Fatalf("rename answered %+v, want the agent renamed and why its bot was not", got)
	}
	if res, err := o.c.Read(ctx, "agent-dispatch", pool.ReadOptions{}); err != nil || res.Agent.ID != ops {
		t.Fatalf("agent-dispatch is %+v (%v), want %s", res.Agent, err, ops)
	}
	require.Equal(t, botNames(t, o.c)[own.AppID], "ops")

	o.slack.refuseUpdates(false)
	if got := renameAgent(t, o.c, "dispatch", "triage"); got.Apps != "" {
		t.Fatalf("rename answered %+v", got)
	}
	require.Equal(t, botNames(t, o.c)[own.AppID], "triage")
}

// An agent with no bot is renamed without asking Slack anything, set up or not.
func TestRenamingAnAgentWithNoBotLeavesSlackAlone(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	if got := renameAgent(t, o.c, "ops", "dispatch"); got.Apps != "" {
		t.Fatalf("before setup, rename answered %+v", got)
	}
	require.NoError(t, o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil))
	bots(t, o.c, slack.BotsRequest{Op: "create", Name: "dispatch", Agent: "cc-00000001"})
	before := len(o.slack.called("apps.manifest.update"))
	if got := renameAgent(t, o.c, "dispatch", "triage"); got.Apps != "" {
		t.Fatalf("after setup, rename answered %+v", got)
	}
	require.Equal(t, len(o.slack.updatedSince(before)), 0)
}

// An app the org brought is its own: renaming its agent leaves it named as it was, and says how to rename it.
func TestABroughtAppKeepsItsNameWhenItsAgentIsRenamed(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	require.NoError(t, o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil))
	bots(t, o.c, slack.BotsRequest{Op: "create", Name: "ops", Agent: "agent-ops", App: "A0BROUGHT",
		ClientID: "their-cid", ClientSecret: "their-csecret", SigningSecret: "their-signing"})
	before := len(o.slack.called("apps.manifest.update"))
	got := renameAgent(t, o.c, "ops", "dispatch")
	if got.Name != "dispatch" || !strings.Contains(got.Apps, "one the org brought") || !strings.Contains(got.Apps, "cdrop slack bots rename A0BROUGHT dispatch") {
		t.Fatalf("rename answered %+v", got)
	}
	if upd := o.slack.updatedSince(before); len(upd) != 0 || botNames(t, o.c)["A0BROUGHT"] != "ops" {
		t.Fatalf("the brought app was changed: %v", upd)
	}
}

// From the console, whoever may change an agent renames it and its bot; a refusal comes back in the answer.
func TestRenamingFromTheConsoleRenamesTheAgentsBot(t *testing.T) {
	l, _, fs, _, _ := staffedLab(t)
	slackWithBots(t, l, "ops", "bob")
	bot := func(name string) string { return consoleAgents(t, l.Ada)[name].Sources[0].Apps[0].Name }

	var out map[string]string
	if code := l.Bob.Call("POST", "agents/bob/rename?org=lab", true, map[string]string{"new_name": "helper"}, &out); code != http.StatusOK || out["apps"] != "" {
		t.Fatalf("Bob renaming bob: %d %v", code, out)
	}
	if bot("helper") != "helper" || bot("ops") != "ops" {
		t.Fatalf("bots are %q and %q, want helper and ops", bot("helper"), bot("ops"))
	}

	fs.refuseUpdates(true)
	out = nil
	if code := l.Ada.Call("POST", "agents/ops/rename?org=lab", true, map[string]string{"new_name": "dispatch"}, &out); code != http.StatusOK ||
		out["name"] != "dispatch" || !strings.Contains(out["apps"], "invalid_manifest") {
		t.Fatalf("Ada renaming ops while Slack refuses: %d %v", code, out)
	}
	require.Equal(t, bot("dispatch"), "ops")
}
