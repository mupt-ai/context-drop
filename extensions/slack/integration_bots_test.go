package slack_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// botEvent sends an event as a bot's app: to its own events path, signed with its secret.
func (o *org) botEvent(t *testing.T, app, secret, id string, ev map[string]any) int {
	t.Helper()
	return o.botEventFrom(t, app, secret, map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": app, "event_id": id, "event": ev})
}

// botEventFrom sends a whole envelope as a bot's app, as botEvent does.
func (o *org) botEventFrom(t *testing.T, app, secret string, env map[string]any) int {
	t.Helper()
	body, _ := json.Marshal(env)
	req, _ := http.NewRequest("POST", o.Srv.URL+"/v1/slack/bots/events/"+app, bytes.NewReader(body))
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
	if made.AppID != "A0000002" || made.Agent != "laptop/cc-00000001" || made.Installed || approvalOf(t, made.InstallURL).Query().Get("client_id") != "own-cid" {
		t.Fatalf("made %+v", made)
	}
	if a := fs.auths("apps.manifest.create"); len(a) != 2 || a[1] != "Bearer xoxe.xoxp-rotated" {
		t.Fatal("not made with the rotated configuration token")
	}
	upd := fs.called("apps.manifest.update")
	if len(upd) != 2 || !strings.Contains(upd[1]["manifest"].(string), o.Srv.URL+"/v1/slack/bots/events/A0000002") {
		t.Fatalf("update %v", upd)
	}

	// One click in Slack installs it.
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	if l := bots(t, c, slack.BotsRequest{Op: "list"}); len(l.Bots) != 1 || !l.Bots[0].Installed {
		t.Fatalf("list %+v", l)
	}
	var raw []byte
	_ = o.Server.Store().EachExtension("slack", func(_ string, d json.RawMessage) error { raw = append(raw, d...); return nil })
	for _, secret := range []string{"xoxb-own", "own-signing", "xoxe.xoxp-rotated", "xoxe-refresh-2"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s stored in the clear", secret)
		}
	}

	// The agent posts as its bot: the bot's token, no borrowed name.
	if _, err := c.Send(ctx, pool.SendRequest{To: "@alex", Text: "Ship?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	posts := fs.called("chat.postMessage")
	auths := fs.auths("chat.postMessage")
	if auths[len(auths)-1] != "Bearer xoxb-own" || posts[len(posts)-1]["username"] != nil {
		t.Fatalf("posted with %s: %v", auths[len(auths)-1], posts[len(posts)-1])
	}

	// A DM to the bot, and a mention of it, reach its agent; only its own secret is accepted.
	dm := map[string]any{"type": "message", "user": "U0000ALX", "text": "yes", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"}
	if code := o.botEvent(t, "A0000002", "signing", "E1", dm); code != http.StatusUnauthorized {
		t.Fatalf("signed by another app: %d", code)
	}
	o.botEvent(t, "A0000002", "own-signing", "E2", dm)
	waitFor(t, "the DM", func() bool { return laptop.SentCount() == 1 })
	mention := map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"}
	o.botEvent(t, "A0000002", "own-signing", "E3", mention)
	waitFor(t, "the mention", func() bool { return laptop.SentCount() == 2 })
	// A DM at the top is answered at the top, with a thread under it the agent's to choose; a mention is
	// answered in a thread under it.
	laptop.Mu.Lock()
	dmText, mentionText := laptop.Sent[0].Text, laptop.Sent[1].Text
	laptop.Mu.Unlock()
	if !strings.Contains(dmText, `cdrop send slack:D0000ALX "..." (or cdrop send slack:D0000ALX/1700000020.000000 "..." to answer in a thread`) {
		t.Fatalf("the DM was handed over as %q, want it answered at the top of the DM", dmText)
	}
	if !strings.Contains(mentionText, `cdrop send slack:C0000DEP/1700000030.000000 "..."`) || strings.Contains(mentionText, "(or cdrop send") {
		t.Fatalf("the mention was handed over as %q, want it answered in a thread under it", mentionText)
	}
	// A reply in that thread, without a mention, reaches it too; channel chatter does not.
	o.botEvent(t, "A0000002", "own-signing", "E4", map[string]any{"type": "message", "user": "U0000ALX", "text": "and?", "channel": "C0000DEP",
		"channel_type": "channel", "ts": "1700000031.000000", "thread_ts": "1700000030.000000"})
	waitFor(t, "the thread reply", func() bool { return laptop.SentCount() == 3 })
	o.botEvent(t, "A0000002", "own-signing", "E5", map[string]any{"type": "message", "user": "U0000ALX", "text": "lunch?", "channel": "C0000DEP",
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
	waitFor(t, "the DM after restart", func() bool { return laptop.SentCount() == 4 })
	// Brought back for the same agent, it still hears the thread it was in.
	o.botEvent(t, "A0000002", "own-signing", "E7b", map[string]any{"type": "message", "user": "U0000ALX", "text": "still there?", "channel": "C0000DEP",
		"channel_type": "channel", "ts": "1700000033.000000", "thread_ts": "1700000030.000000"})
	waitFor(t, "the thread reply after restart", func() bool { return laptop.SentCount() == 5 })

	// Delete removes the app from Slack, and its events stop.
	bots(t, c, slack.BotsRequest{Op: "delete", Name: "Shipper"})
	if del := fs.called("apps.manifest.delete"); len(del) != 1 || del[0]["app_id"] != "A0000002" {
		t.Fatalf("delete %v", del)
	}
	if code := o.botEvent(t, "A0000002", "own-signing", "E8", dm); code != http.StatusNotFound {
		t.Fatalf("event after delete: %d", code)
	}
	if laptop.SentCount() != 5 {
		t.Fatalf("delivered %d, want 5", laptop.SentCount())
	}
	// Without a bot, the agent posts through the org app again.
	if _, err := c.Send(ctx, pool.SendRequest{To: "@alex", Text: "back", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if a := fs.auths("chat.postMessage"); a[len(a)-1] != "Bearer xoxb-secret" {
		t.Fatalf("after delete posted with %s", a[len(a)-1])
	}
}

// `hire app` is a hire's bot from a terminal. Until the org gave the server its token there is none to make,
// and it says what gives one. Then it makes the bot, named for the hire and speaking for it; asked again it
// gives that bot's link, not a second bot; once the bot is approved it has no link to give; and it deletes it.
func TestAHireIsGivenItsBotAndLosesItFromATerminal(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	app := func(remove bool) []hires.HireApp {
		t.Helper()
		var out struct{ Apps []hires.HireApp }
		if err := o.c.Post(ctx, "agents/app", map[string]any{"name": "ops", "remove": remove}, &out); err != nil {
			t.Fatal(err)
		}
		return out.Apps
	}
	mine := func() []slack.BotView { return bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots }

	if got := app(false); len(got) != 1 || got[0].Name != "" || got[0].Setup != "cdrop slack setup" || len(mine()) != 0 {
		t.Fatalf("before the org's Slack setup: %+v, want the command that lets it have one", got)
	}
	if err := o.c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil); err != nil {
		t.Fatal(err)
	}
	made := app(false)
	if len(made) != 1 || !made[0].Made || made[0].Name != "ops" || made[0].Title != "Slack" || made[0].InstallURL == "" {
		t.Fatalf("made: %+v, want a bot named ops and where it is approved", made)
	}
	if all := mine(); len(all) != 1 || all[0].Agent != ops || all[0].Name != "ops" {
		t.Fatalf("the org's bots: %+v, want one that speaks for %s", all, ops)
	}
	again := app(false)
	if len(again) != 1 || again[0].Made || again[0].Name != "ops" || again[0].InstallURL == "" || len(mine()) != 1 {
		t.Fatalf("asked again: %+v, want the same bot's link and no second bot", again)
	}
	u, _ := url.Parse(again[0].InstallURL)
	if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	if got := app(false); len(got) != 1 || got[0].Made || got[0].Name != "ops" || got[0].InstallURL != "" {
		t.Fatalf("once approved: %+v, want the bot and no link", got)
	}
	// Archived, the bot is not in use, and the name is still the hire's: it is brought back, not made twice.
	bots(t, o.c, slack.BotsRequest{Op: "archive", Name: "ops"})
	if got := app(false); len(got) != 1 || got[0].Failed != "" || got[0].Name != "ops" || got[0].InstallURL != "" || len(mine()) != 1 || mine()[0].Archived {
		t.Fatalf("with its bot archived: %+v and %+v, want that bot back in use", got, mine())
	}
	if got := app(true); len(got) != 1 || !got[0].Removed || got[0].Name != "ops" || len(mine()) != 0 {
		t.Fatalf("removed: %+v, with %d bots left", got, len(mine()))
	}
	if got := app(true); len(got) != 0 {
		t.Fatalf("removed again: %+v, want nothing to remove", got)
	}
}

// A bot made for a hire by its name speaks for the one agent that has the name, by its full ID, so
// it speaks for no other made under the name later. There is none for a name no agent has.
func TestABotCanSpeakForAHireByName(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	if err := o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Agent: "agent-ops"}).Bots[0]
	if made.Agent != ops {
		t.Fatalf("bot speaks for %q, want the hire %q", made.Agent, ops)
	}
	err := o.c.Post(context.Background(), "slack/bots", slack.BotsRequest{Op: "create", Name: "Ghost", Agent: "agent-ghost"}, nil)
	if err == nil || !strings.Contains(err.Error(), "no agent agent-ghost") {
		t.Fatalf("a bot for a hire there is not: %v", err)
	}
	// A machine from before `cdrop hire app` names the hire apart from the agent. It is told how it is named
	// now, and no bot is made that would speak for nothing.
	for _, old := range []string{"hire", "persistent"} {
		err := o.c.Post(context.Background(), "slack/bots", map[string]string{"op": "create", "name": "Older", old: "ops"}, nil)
		if err == nil || !strings.Contains(err.Error(), "--agent agent-ops") {
			t.Fatalf("a bot made with %q naming its hire: %v", old, err)
		}
	}
	if l := bots(t, o.c, slack.BotsRequest{Op: "list"}); len(l.Bots) != 1 {
		t.Fatalf("bots after the refused ones: %+v", l.Bots)
	}
}

// What a person says to an agent's own bot is marked by that bot: handed over at once, and seen only when
// its agent takes the message in, which for an agent in the middle of something is later.
func TestAMessageToABotIsMarkedSeenByTheBotOnceItsAgentTakesItIn(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	laptop.Mu.Lock()
	laptop.Confirms = true
	laptop.Mu.Unlock()
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	const ts = "1700000020.000000"
	o.botEvent(t, made.AppID, "own-signing", "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "ship it", "channel": "D0000ALX", "channel_type": "im", "ts": ts})
	waitFor(t, "the DM to reach the agent", func() bool { return laptop.SentCount() == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := fs.reactions("add", ts); len(got) != 1 || got[0] != "incoming_envelope" {
		t.Fatalf("reactions %v before the agent took it in, want only delivered", got)
	}

	laptop.TakeIn("cc-00000001", "ship it")
	waitFor(t, "delivered to give way to seen", func() bool { return len(fs.reactions("add", ts)) == 2 && len(fs.reactions("remove", ts)) == 1 })
	if add, remove := fs.reactions("add", ts), fs.reactions("remove", ts); add[1] != "eyes" || remove[0] != "incoming_envelope" {
		t.Fatalf("added %v and took off %v, want seen in place of delivered", add, remove)
	}
	// The bot's own token: the org's app is not in a DM with the bot.
	for _, method := range []string{"reactions.add", "reactions.remove"} {
		for _, auth := range fs.auths(method) {
			if auth != "Bearer xoxb-own" {
				t.Fatalf("%s as %s, want the bot", method, auth)
			}
		}
	}

	// An agent that ends before it sees what was said: the bot says so once in the conversation, however
	// many messages were waiting, and how to give it another agent.
	for i, text := range []string{"and the docs?", "hello?"} {
		o.botEvent(t, made.AppID, "own-signing", fmt.Sprintf("E%d", i+2), map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "D0000ALX",
			"channel_type": "im", "ts": fmt.Sprintf("17000000%d.000000", 30+i)})
	}
	waitFor(t, "both to reach the agent", func() bool { return laptop.SentCount() == 3 })
	laptop.Mu.Lock()
	laptop.AgentList = nil
	laptop.Mu.Unlock()
	waitFor(t, "the DM to hear the agent ended", func() bool { return len(fs.posted("ended before it saw your message")) > 0 })
	time.Sleep(300 * time.Millisecond)
	if said := fs.posted("ended before it saw your message"); len(said) != 1 || !strings.Contains(said[0], `cdrop slack bots restart "Deployer"`) {
		t.Fatalf("said %q, want it once, with how to give the bot another agent", said)
	}
}

// Slack revokes a configuration token well before the server would renew it, as when a newer one is
// generated for the workspace. A bot asked for with such a token is made all the same, with the token its
// refresh token renews. Where Slack will not renew it either, the server forgets the token, so the org is
// asked for another rather than told it has one, and keeps its app and bots; a new token from setup makes
// bots again.
func TestAConfigurationTokenSlackRevokedIsRenewedOrAskedForAgain(t *testing.T) {
	_, fs, _, c := slackOrg(t)
	ctx := context.Background()
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	revoke := func(token string, spent bool) {
		fs.mu.Lock()
		fs.revoked, fs.spent = token, spent
		fs.mu.Unlock()
	}

	revoke("xoxe.xoxp-rotated", false)
	var out slack.BotsResult
	if err := c.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}, &out); err != nil || len(out.Bots) != 1 {
		t.Fatalf("a bot with a token Slack revoked: %+v, %v, want it made with a renewed one", out, err)
	}
	made := out.Bots[0]
	auths, renewals := fs.auths("apps.manifest.create"), fs.called("tooling.tokens.rotate")
	if made.AppID == "" || auths[len(auths)-1] != "Bearer xoxe.xoxp-renewed" || len(renewals) != 2 || renewals[1]["refresh_token"] != "xoxe-refresh-2" {
		t.Fatalf("made %+v with %v after renewals %v, want it made with the renewed token", made, auths, renewals)
	}

	revoke("xoxe.xoxp-renewed", true)
	err := c.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: "Reviewer", Agent: "cc-00000001"}, nil)
	var perr *pool.Error
	if !errors.As(err, &perr) || perr.Code != slack.TokenLost || !strings.Contains(perr.Message, "cdrop slack setup") {
		t.Fatalf("a bot with a token Slack will not renew: %v, want %s and how to give another", err, slack.TokenLost)
	}
	var st slack.Status
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || st.BotsReady || st.AppID == "" {
		t.Fatalf("status %+v, %v: want no token for bots, and the org's app kept", st, err)
	}
	if have := bots(t, c, slack.BotsRequest{Op: "list"}).Bots; len(have) != 1 || have[0].Name != "Deployer" {
		t.Fatalf("bots %+v, want the one that was made", have)
	}

	revoke("", false)
	var again slack.SetupResult
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-3"}, &again); err != nil || !again.Kept || again.AppID != st.AppID {
		t.Fatalf("setup with a new token: %+v, %v, want the org's app kept", again, err)
	}
	if b := bots(t, c, slack.BotsRequest{Op: "create", Name: "Reviewer", Agent: "cc-00000001"}).Bots[0]; b.AppID == "" || b.AppID == made.AppID {
		t.Fatalf("a bot after the new token: %+v", b)
	}
}

// A hire with a bot of its own is told what its tools take, as through the org's app: a DM at the
// top of the conversation is answered at the top, a reply in a DM's thread in that thread, and a mention in a
// thread under it.
func TestAHiresBotAnswersADMAtTheTopAndAThreadInTheThread(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	if err := o.c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Agent: "agent-ops"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	answer := func(text string) map[string]any {
		t.Helper()
		var got map[string]any
		waitFor(t, "the answer to "+text, func() bool {
			for _, p := range o.posts() {
				if p["text"] == "you said: "+text {
					got = p
				}
			}
			return got != nil
		})
		return got
	}

	o.botEvent(t, made.AppID, "own-signing", "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "hi", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000070.000000"})
	if got := answer("hi"); got["channel"] != "D0000ALX" || got["thread_ts"] != nil {
		t.Fatalf("it answered a DM at the top with %v, want an answer at the top of the DM", got)
	}
	if _, got := o.slackTool(t, ops, "1700000070.000000", "message_slack"); !strings.Contains(got, "sent to channel D0000ALX, at the top of the DM") {
		t.Fatalf("it was told %q, want its answer said to be at the top of the DM", got)
	}
	if a := o.slack.auths("chat.postMessage"); a[len(a)-1] != "Bearer xoxb-own" {
		t.Fatalf("answered as %s, want its own bot", a[len(a)-1])
	}

	o.botEvent(t, made.AppID, "own-signing", "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "in a thread", "channel": "D0000ALX", "channel_type": "im",
		"ts": "1700000071.000000", "thread_ts": "1700000070.000000"})
	if got := answer("in a thread"); got["thread_ts"] != "1700000070.000000" {
		t.Fatalf("it answered a reply in a DM's thread with %v, want it in that thread", got)
	}

	o.botEvent(t, made.AppID, "own-signing", "E3", map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000072.000000"})
	if got := answer("@Ops status?"); got["channel"] != "C0000DEP" || got["thread_ts"] != "1700000072.000000" {
		t.Fatalf("it answered a mention with %v, want it in a thread under the mention", got)
	}
}

// approvalOf is where a bot's install link sends the person: Slack's page approving the bot, once the server has
// given its app the manifest bots have now.
func approvalOf(t *testing.T, link string) *url.URL {
	t.Helper()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	u, err := url.Parse(res.Header.Get("Location"))
	if res.StatusCode != http.StatusFound || err != nil || u.Host != "slack.com" {
		t.Fatalf("the install link answered %d, sending the person to %q, want Slack's page approving the bot", res.StatusCode, res.Header.Get("Location"))
	}
	return u
}

// pngBytes is a small PNG image.
func pngBytes(t *testing.T) []byte { return pngOf(t, image.NewRGBA(image.Rect(0, 0, 3, 2))) }

// noisyPNG is a PNG of noise, which doesn't compress: as large as a big screenshot, at about 3 MB.
func noisyPNG(t *testing.T) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 1000, 800))
	r := rand.New(rand.NewPCG(1, 2))
	for i := range img.Pix {
		img.Pix[i] = byte(r.Uint32())
	}
	return pngOf(t, img)
}

func pngOf(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// shot is a screenshot as Slack's events give it, with the private addresses agents must never be given.
func shot(id, name, mimetype string, size int) map[string]any {
	return map[string]any{"id": id, "name": name, "mimetype": mimetype, "size": size,
		"url_private": "https://files.slack.com/files-pri/T1-" + id + "/" + name, "url_private_download": "https://files.slack.com/files-pri/T1-" + id + "/download/" + name}
}

// upload puts a file on the fake Slack, as files.info tells of it, posted by Alex in channel, and what its
// host answers for it.
func (o *staffed) upload(id, channel, mimetype string, size int, d fakeDownload, change ...func(map[string]any)) {
	path := "files-pri/T1-" + id + "/download"
	info := map[string]any{"id": id, "user": "U0000ALX", "mimetype": mimetype, "size": size, "ims": []any{channel},
		"url_private_download": o.ext.API + "/" + path}
	for _, c := range change {
		c(info)
	}
	o.slack.mu.Lock()
	defer o.slack.mu.Unlock()
	if o.slack.files == nil {
		o.slack.files, o.slack.downloads = map[string]map[string]any{}, map[string]fakeDownload{}
	}
	o.slack.files[id], o.slack.downloads[path] = info, d
}

// turnOf is the message the worker was given whose text has marker in it, once it has been.
func turnOf(t *testing.T, w *fakeWorker, marker string) workerTurn {
	t.Helper()
	var got workerTurn
	waitFor(t, "the message with "+marker, func() bool {
		for _, turn := range w.Given() {
			if strings.Contains(turn.Text, marker) {
				got = turn
				return true
			}
		}
		return false
	})
	return got
}

// toldNoSecrets fails when what an agent was given names where Slack keeps a file, or a token.
func toldNoSecrets(t *testing.T, given string) {
	t.Helper()
	for _, leak := range []string{"files.slack.com", "files-pri", "url_private", "xoxb-", "Bearer", "127.0.0.1"} {
		if strings.Contains(given, leak) {
			t.Fatalf("the agent was given %q, which names %s", given, leak)
		}
	}
}

// fetched lists the Authorization each request for a file on the fake Slack's host came with.
func (o *staffed) fetched() []string {
	o.slack.mu.Lock()
	defer o.slack.mu.Unlock()
	var out []string
	for _, c := range o.slack.calls {
		if strings.HasPrefix(c.Method, "files-pri/") {
			out = append(out, c.Auth)
		}
	}
	return out
}

// botFor makes the hire ops a bot of its own, installed, on an org whose server's worker is w.
func botFor(t *testing.T) (*staffed, slack.BotView, *fakeWorker) {
	t.Helper()
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	o.ops(t)
	if err := o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Agent: "agent-ops"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	return o, made, fakeWorkerOf(t, agents)
}

func TestAHiresBotGivesItTheScreenshotsADMCameWith(t *testing.T) {
	o, made, w := botFor(t)
	shotPNG := pngBytes(t)
	want := []workerImage{{Data: base64.StdEncoding.EncodeToString(shotPNG), MimeType: "image/png", Name: "screen shot.png"}}
	given := fmt.Sprintf("[Attached on Slack, and given to you with this message: screen shot.png (image/png, %d bytes).]", len(shotPNG))
	o.upload("F0000SHO", "D0000ALX", "image/png", len(shotPNG), fakeDownload{Body: shotPNG})
	dm := func(id, text, ts string, files ...any) {
		ev := map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "text": text, "channel": "D0000ALX", "channel_type": "im", "ts": ts, "files": files}
		o.botEvent(t, made.AppID, "own-signing", id, ev)
	}

	// Seeing the worker's request is not the same as settling its receipt. Keep
	// these messages standalone rather than offering the next one's attachments
	// for steering while the current input is still active.
	settledTurn := func(ts string, wantFetches int) workerTurn {
		t.Helper()
		got := turnOf(t, w, "ts: "+ts)
		waitFor(t, "receipt for "+ts, func() bool {
			var list hires.List
			return o.c.Post(t.Context(), "agents/list", struct{}{}, &list) == nil && len(list.Agents) == 1 && list.Agents[0].Waiting == 0
		})
		fetched := o.fetched()
		if len(fetched) != wantFetches || slices.ContainsFunc(fetched, func(auth string) bool { return auth != "Bearer xoxb-own" }) {
			t.Fatalf("after %s fetched files as %v, want %d cumulative downloads as the bot that took the message", ts, fetched, wantFetches)
		}
		return got
	}

	dm("E1", "this", "1700000080.000000", shot("F0000SHO", "screen\nshot.png", "image/png", len(shotPNG)))
	got := settledTurn("1700000080.000000", 1)
	if !slices.Equal(got.Images, want) {
		t.Fatalf("it was given the images %+v, want the screenshot as it is on Slack", got.Images)
	}
	if !strings.HasSuffix(got.Text, "\n\nthis\n\n"+given) {
		t.Fatalf("it was told %q, want what was said and the screenshot named", got.Text)
	}
	toldNoSecrets(t, got.Text)
	if a := o.slack.auths("files.info"); len(a) != 1 || a[0] != "Bearer xoxb-own" {
		t.Fatalf("asked Slack for the file as %v, want the bot that took the message, once", a)
	}

	// A screenshot alone is a message all the same; one Slack gives no more than the ID of is said to be there.
	dm("E2", "", "1700000081.000000", shot("F0000SHO", "screen\nshot.png", "image/png", len(shotPNG)), map[string]any{"id": "F0000HID", "file_access": "check_file_info"})
	got = settledTurn("1700000081.000000", 2)
	if !slices.Equal(got.Images, want) || !strings.HasSuffix(got.Text, "\n\n"+given+"\n"+
		"[Attached on Slack, which you can't open: a file. Ask them for what you need from it as text.]") {
		t.Fatalf("it was given %q with %d images, want the screenshot, and the file it can't see said to be there", got.Text, len(got.Images))
	}

	// In a DM shared with another organization nothing is fetched.
	o.botEventFrom(t, made.AppID, "own-signing", map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": made.AppID, "event_id": "E3", "is_ext_shared_channel": true,
		"event": map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "text": "from outside", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000082.000000",
			"files": []any{shot("F0000SHO", "shot.png", "image/png", len(shotPNG))}}})
	got = settledTurn("1700000082.000000", 2)
	if len(got.Images) != 0 || !strings.Contains(got.Text, "[Attached on Slack, which you can't open: shot.png") {
		t.Fatalf("in Slack Connect it was given %q with %d images, want the file named and not given", got.Text, len(got.Images))
	}

	// A bot Slack says may not read files (files:read was taken from it) is shown as needing approving again,
	// and the agent is told how that is done.
	o.slack.mu.Lock()
	o.slack.noFiles = "xoxb-own"
	o.slack.mu.Unlock()
	dm("E4", "and this", "1700000083.000000", shot("F0000SHO", "shot.png", "image/png", len(shotPNG)))
	got = settledTurn("1700000083.000000", 2)
	if len(got.Images) != 0 || !strings.Contains(got.Text, "could not be opened: shot.png (your Slack bot may not open files until it is approved again in Slack: `cdrop hire app ops` gives the link).") {
		t.Fatalf("without files:read it was given %q with %d images, want it told how its bot is approved again", got.Text, len(got.Images))
	}
	if b := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0]; !b.Installed || !b.Outdated || b.InstallURL == "" {
		t.Fatalf("the bot is listed as %+v, want it installed, needing approving again, with the link that does it", b)
	}
}

func TestAScreenshotIsTakenOnlyFromSlacksFileHostAndOnlyAsTheImageItSaysItIs(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	ops := o.ops(t)
	w := fakeWorkerOf(t, agents)
	var elsewhere atomic.Int32
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(away.Close)
	shotPNG, large := pngBytes(t), noisyPNG(t)
	huge := append(slices.Clone(shotPNG), make([]byte, 5<<20)...)
	for i, c := range []struct {
		name   string
		d      fakeDownload
		change func(map[string]any)
		want   string // what it is told, or "" for the image given
	}{
		{name: "ok.png", d: fakeDownload{Body: shotPNG}},
		{name: "away.png", d: fakeDownload{Body: shotPNG}, change: func(f map[string]any) { f["url_private_download"] = away.URL + "/files-pri/T1-F/download" },
			want: "Slack gave no address it may be fetched from"},
		{name: "moved.png", d: fakeDownload{Status: http.StatusFound, Location: away.URL + "/stolen"}, want: "Slack would not give it"},
		{name: "page.png", d: fakeDownload{Body: []byte("<!DOCTYPE html><html>sign in</html>")}, want: "only PNG and JPEG images are opened"},
		{name: "huge.png", d: fakeDownload{Body: huge}, want: "it is larger than 5 MB"},
		{name: "big.png", d: fakeDownload{Body: shotPNG}, change: func(f map[string]any) { f["size"] = 6 << 20 }, want: "it is larger than 5 MB"},
		{name: "bobs.png", d: fakeDownload{Body: shotPNG}, change: func(f map[string]any) { f["user"] = "U0000BOB" }, want: "it is not a file this message came with"},
		{name: "theirs.png", d: fakeDownload{Body: shotPNG}, change: func(f map[string]any) { f["ims"] = []any{"D0000BOB"} }, want: "it is not a file this message came with"},
		// Last: every read of the conversation after it loads it again, which takes seconds under the race detector.
		{name: "large.png", d: fakeDownload{Body: large}},
	} {
		id := fmt.Sprintf("F%07d", i)
		var change []func(map[string]any)
		if c.change != nil {
			change = append(change, c.change)
		}
		o.upload(id, "D0000ALX", "image/png", len(shotPNG), c.d, change...)
		ts := fmt.Sprintf("17000001%02d.000000", i)
		o.slackEvent(t, fmt.Sprintf("E%d", i), map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "text": "look", "channel": "D0000ALX",
			"channel_type": "im", "ts": ts, "files": []any{shot(id, c.name, "image/png", len(shotPNG))}})
		got := turnOf(t, w, "ts: "+ts)
		toldNoSecrets(t, got.Text)
		switch {
		case c.want == "" && (len(got.Images) != 1 || got.Images[0].Data != base64.StdEncoding.EncodeToString(c.d.Body)):
			t.Fatalf("%s: it was given %d images, want the screenshot", c.name, len(got.Images))
		case c.want != "" && (len(got.Images) != 0 || !strings.Contains(got.Text, "could not be opened: "+c.name+" ("+c.want+")")):
			t.Fatalf("%s: it was given %q with %d images, want it told %q", c.name, got.Text, len(got.Images), c.want)
		}
		// The private journal keeps the same message and attachments the worker received.
		scope, saved := o.slackJournalEntry(t, ops, ts, "the durable message for "+ts, func(e slackJournalEntry) bool { return e.Role == "user" })
		if scope != got.Scope || saved.Text != got.Text || !slices.Equal(saved.Images, got.Images) {
			t.Fatalf("%s: the private journal did not preserve the input and images in the worker's scope", c.name)
		}
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("%d requests went to a host other than Slack's", n)
	}
	for _, a := range o.fetched() {
		if a != "Bearer xoxb-secret" {
			t.Fatalf("a file was fetched as %q, want the org's app that took the message", a)
		}
	}
}

func TestTheAppsFrontAgentIsToldOfTheFilesItCantOpenAndNoMoreThanTenByName(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	o.ops(t)
	var files []any
	for i := range 12 {
		files = append(files, shot(fmt.Sprintf("F%07d", i), fmt.Sprintf("notes%02d.pdf", i), "application/pdf", 2<<20))
	}
	o.slackEvent(t, "E1", map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "text": "what's wrong here?",
		"channel": "D0000ALX", "channel_type": "im", "ts": "1700000090.000000", "files": files})
	got := turnOf(t, fakeWorkerOf(t, agents), "what's wrong here?")
	if !strings.Contains(got.Text, "notes09.pdf (application/pdf, 2.0 MB); and 2 more. Ask them") || strings.Contains(got.Text, "notes10.pdf") || len(got.Images) != 0 {
		t.Fatalf("it was given %q, want ten files named and the rest counted, and none fetched", got.Text)
	}
	if a := o.slack.auths("files.info"); len(a) != 0 {
		t.Fatalf("asked Slack about %d files, want none: only images are fetched", len(a))
	}
}

// A file is fetched when the agent takes its message in, which may be a while after it was sent: by then the
// bot may be gone, and nothing is fetched through it.
func TestAScreenshotIsNotFetchedThroughABotUninstalledSinceItWasSent(t *testing.T) {
	slow := newFakeWorker(t)
	slow.Stall, slow.Stalled, slow.Resume = true, make(chan struct{}), make(chan struct{})
	agents := newAgents(t, "")
	agents.Worker = slow.URL
	o := staffedOrg(t, agents)
	ops := o.ops(t)
	if err := o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Agent: "agent-ops"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	shotPNG := pngBytes(t)
	o.upload("F0000SHO", "D0000ALX", "image/png", len(shotPNG), fakeDownload{Body: shotPNG})
	dm := func(id, text, ts string, files ...any) {
		o.botEvent(t, made.AppID, "own-signing", id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "D0000ALX", "channel_type": "im", "ts": ts, "files": files})
	}
	// This turn has a different scope, so the screenshot waits in the inbox
	// rather than being materialized for a compatible steering offer.
	if _, err := o.c.Send(t.Context(), pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "stall once"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slow.Stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the model was never asked")
	}
	dm("E2", "this", "1700000101.000000", shot("F0000SHO", "shot.png", "image/png", len(shotPNG)))
	waitFor(t, "the screenshot's message to be queued", func() bool {
		var n int
		return o.Server.Store().DB().QueryRow(`SELECT count(*) FROM receipts WHERE message LIKE ?`, "%/1700000101.000000/%").Scan(&n) == nil && n == 1
	})
	o.botEvent(t, made.AppID, "own-signing", "E3", map[string]any{"type": "app_uninstalled"})
	waitFor(t, "the bot to be uninstalled", func() bool {
		return !bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0].Installed
	})
	close(slow.Resume)
	got := turnOf(t, slow, "ts: 1700000101.000000")
	if len(got.Images) != 0 || !strings.Contains(got.Text, "could not be opened: shot.png (the Slack app that took the message is no longer installed)") {
		t.Fatalf("after the bot was uninstalled it was given %q with %d images, want it told the bot is gone", got.Text, len(got.Images))
	}
	if len(o.slack.auths("files.info"))+len(o.fetched()) != 0 {
		t.Fatal("Slack was asked for the file through an uninstalled bot")
	}
}

// Bots made before bots asked for files:read work as they did, and are approved again in Slack to open the images
// people send their agents. Bots made now ask for it when they are installed.
func TestABotMadeBeforeBotsCouldReadFilesIsApprovedAgainOnceAndThenGivesItsAgentImages(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	o.ops(t)
	w := fakeWorkerOf(t, agents)
	if err := o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	approve := func(link string) {
		t.Helper()
		u := approvalOf(t, link)
		if !slices.Contains(strings.Split(u.Query().Get("scope"), ","), "files:read") {
			t.Fatalf("the link asks for %q, want files:read among them", u.Query().Get("scope"))
		}
		if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
			t.Fatalf("install %d: %s", code, page)
		}
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Agent: "agent-ops"}).Bots[0]
	if m := o.slack.called("apps.manifest.create"); !strings.Contains(fmt.Sprint(m[len(m)-1]["manifest"]), "files:read") {
		t.Fatal("a new bot's app is made without files:read")
	}
	approve(made.InstallURL)
	if b := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0]; !b.Installed || b.Outdated {
		t.Fatalf("a bot made now is listed as %+v, want it installed with nothing left to approve", b)
	}

	// The bot as one made before bots asked for files:read was kept: its app's manifest and its grant lack it.
	var st map[string]any
	if err := o.Server.Store().UpdateExtension(context.Background(), "slack", "acme", &st, func() error {
		for _, b := range st["bots"].([]any) {
			delete(b.(map[string]any), "scopes")
			delete(b.(map[string]any), "asks")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	o.slack.mu.Lock()
	o.slack.granted, o.slack.noFiles = "app_mentions:read,im:history,chat:write", "xoxb-own"
	o.slack.mu.Unlock()
	if b := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0]; !b.Installed || !b.Outdated || b.InstallURL == "" {
		t.Fatalf("a bot made before files:read is listed as %+v, want it installed, needing approving again, with the link", b)
	}

	// Approving it again: opening the link gives its app files:read, and Slack's page approving it grants it.
	again := bots(t, o.c, slack.BotsRequest{Op: "install", Name: "Ops"}).Bots[0]
	o.slack.mu.Lock()
	o.slack.granted, o.slack.noFiles = "", ""
	o.slack.mu.Unlock()
	updates := len(o.slack.called("apps.manifest.update"))
	approve(again.InstallURL)
	if m := o.slack.called("apps.manifest.update"); len(m) != updates+1 || !strings.Contains(fmt.Sprint(m[len(m)-1]["manifest"]), "files:read") {
		t.Fatal("its app was not given files:read before it was approved again")
	}
	if b := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0]; !b.Installed || b.Outdated || b.InstallURL != "" {
		t.Fatalf("approved again, the bot is listed as %+v, want it installed with nothing left to approve", b)
	}
	// Its manifest has files:read now: opening a link again leaves it be.
	approve(bots(t, o.c, slack.BotsRequest{Op: "install", Name: "Ops"}).Bots[0].InstallURL)
	if len(o.slack.called("apps.manifest.update")) != updates+1 {
		t.Fatal("an app with files:read was given its manifest again")
	}

	shotPNG := pngBytes(t)
	o.upload("F0000SHO", "D0000ALX", "image/png", len(shotPNG), fakeDownload{Body: shotPNG})
	o.botEvent(t, made.AppID, "own-signing", "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "this", "channel": "D0000ALX", "channel_type": "im",
		"ts": "1700000110.000000", "files": []any{shot("F0000SHO", "shot.png", "image/png", len(shotPNG))}})
	if got := turnOf(t, w, "ts: 1700000110.000000"); len(got.Images) != 1 || got.Images[0].Data != base64.StdEncoding.EncodeToString(shotPNG) {
		t.Fatalf("approved again, its agent was given %d images, want the screenshot", len(got.Images))
	}
}
