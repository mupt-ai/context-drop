package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// botEvent sends an event as a bot's app: to its own events path, signed with its secret.
func (o *org) botEvent(t *testing.T, app, secret, id string, ev map[string]any) int {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": app, "event_id": id, "event": ev})
	req, _ := http.NewRequest("POST", o.srv.URL+"/v1/slack/bots/events/"+app, bytes.NewReader(body))
	for k, v := range slack.Sign(secret, body, time.Now()) {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func bots(t *testing.T, c pool.Client, req slack.BotsRequest) slack.BotsResult {
	t.Helper()
	var out slack.BotsResult
	if err := c.Post(context.Background(), "slack/bots", req, &out); err != nil {
		t.Fatalf("%s: %v", req.Op, err)
	}
	return out
}

func TestAnAgentGetsItsOwnSlackBotFromCreateToDelete(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()

	// Setup is the one Slack setup: it rotates the pair at once, keeps only sealed copies, and gives the
	// org (here on the old shared app) its own app, A0000002.
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := fs.called("tooling.tokens.rotate"); len(got) != 1 || got[0]["refresh_token"] != "xoxe-refresh-1" {
		t.Fatalf("rotate %v", got)
	}

	// Create: an app from a manifest with no events, then pointed at its own events path.
	made := bots(t, c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0]
	if made.AppID != "A0000002" || made.Agent != "laptop/cc-00000001" || made.Installed || !strings.Contains(made.InstallURL, "client_id=own-cid") {
		t.Fatalf("made %+v", made)
	}
	if a := fs.auths("apps.manifest.create"); len(a) != 2 || a[1] != "Bearer xoxe.xoxp-rotated" {
		t.Fatal("not made with the rotated configuration token")
	}
	upd := fs.called("apps.manifest.update")
	if len(upd) != 2 || !strings.Contains(upd[1]["manifest"].(string), o.srv.URL+"/v1/slack/bots/events/A0000002") {
		t.Fatalf("update %v", upd)
	}

	// One click in Slack installs it.
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	if l := bots(t, c, slack.BotsRequest{Op: "list"}); len(l.Bots) != 1 || !l.Bots[0].Installed {
		t.Fatalf("list %+v", l)
	}
	var raw []byte
	_ = o.server.store.EachExtension("slack", func(_ string, d json.RawMessage) error { raw = append(raw, d...); return nil })
	for _, secret := range []string{"xoxb-own", "own-signing", "xoxe.xoxp-rotated", "xoxe-refresh-2"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s stored in the clear", secret)
		}
	}

	// The agent posts as its bot: the bot's token, no borrowed name.
	if _, err := c.Send(ctx, pool.SendRequest{Slack: "@avyay", Text: "Ship?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	posts := fs.called("chat.postMessage")
	auths := fs.auths("chat.postMessage")
	if auths[len(auths)-1] != "Bearer xoxb-own" || posts[len(posts)-1]["username"] != nil {
		t.Fatalf("posted with %s: %v", auths[len(auths)-1], posts[len(posts)-1])
	}

	// A DM to the bot, and a mention of it, reach its agent; only its own secret is accepted.
	dm := map[string]any{"type": "message", "user": "U0000AVY", "text": "yes", "channel": "D0000AVY", "channel_type": "im", "ts": "1700000020.000000"}
	if code := o.botEvent(t, "A0000002", "signing", "E1", dm); code != http.StatusUnauthorized {
		t.Fatalf("signed by another app: %d", code)
	}
	o.botEvent(t, "A0000002", "own-signing", "E2", dm)
	waitFor(t, "the DM", func() bool { return laptop.sentCount() == 1 })
	mention := map[string]any{"type": "app_mention", "user": "U0000AVY", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"}
	o.botEvent(t, "A0000002", "own-signing", "E3", mention)
	waitFor(t, "the mention", func() bool { return laptop.sentCount() == 2 })
	// A reply in that thread, without a mention, reaches it too; channel chatter does not.
	o.botEvent(t, "A0000002", "own-signing", "E4", map[string]any{"type": "message", "user": "U0000AVY", "text": "and?", "channel": "C0000DEP",
		"channel_type": "channel", "ts": "1700000031.000000", "thread_ts": "1700000030.000000"})
	waitFor(t, "the thread reply", func() bool { return laptop.sentCount() == 3 })
	o.botEvent(t, "A0000002", "own-signing", "E5", map[string]any{"type": "message", "user": "U0000AVY", "text": "lunch?", "channel": "C0000DEP",
		"channel_type": "channel", "ts": "1700000032.000000"})

	// Rename, archive, restart.
	bots(t, c, slack.BotsRequest{Op: "rename", Name: "Deployer", NewName: "Shipper"})
	if upd := fs.called("apps.manifest.update"); !strings.Contains(upd[len(upd)-1]["manifest"].(string), `"name":"Shipper"`) {
		t.Fatalf("rename manifest %v", upd[len(upd)-1])
	}
	bots(t, c, slack.BotsRequest{Op: "archive", Name: "Shipper"})
	o.botEvent(t, "A0000002", "own-signing", "E6", dm)
	waitFor(t, "the archived notice", func() bool {
		p := fs.called("chat.postMessage")
		return strings.Contains(p[len(p)-1]["text"].(string), "archived")
	})
	bots(t, c, slack.BotsRequest{Op: "restart", Name: "Shipper"})
	o.botEvent(t, "A0000002", "own-signing", "E7", dm)
	waitFor(t, "the DM after restart", func() bool { return laptop.sentCount() == 4 })

	// Delete removes the app from Slack, and its events stop.
	bots(t, c, slack.BotsRequest{Op: "delete", Name: "Shipper"})
	if del := fs.called("apps.manifest.delete"); len(del) != 1 || del[0]["app_id"] != "A0000002" {
		t.Fatalf("delete %v", del)
	}
	if code := o.botEvent(t, "A0000002", "own-signing", "E8", dm); code != http.StatusNotFound {
		t.Fatalf("event after delete: %d", code)
	}
	if laptop.sentCount() != 4 {
		t.Fatalf("delivered %d, want 4", laptop.sentCount())
	}
	// Without a bot, the agent posts through the org app again.
	if _, err := c.Send(ctx, pool.SendRequest{Slack: "@avyay", Text: "back", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if a := fs.auths("chat.postMessage"); a[len(a)-1] != "Bearer xoxb-secret" {
		t.Fatalf("after delete posted with %s", a[len(a)-1])
	}
}

func TestABotCanSpeakForAPersistentAgentByName(t *testing.T) {
	_, _, _, c := slackOrg(t)
	if err := c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, c, slack.BotsRequest{Op: "create", Name: "Ops", Persistent: "ops"}).Bots[0]
	if want := persistent.AgentID("acme", "ops"); made.Agent != want {
		t.Fatalf("bot speaks for %q, want the persistent agent %q", made.Agent, want)
	}
}
