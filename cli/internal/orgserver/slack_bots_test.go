package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions/slack"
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
	if _, err := c.Send(ctx, pool.SendRequest{Slack: "@alex", Text: "Ship?", Agent: "cc-00000001"}); err != nil {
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
	waitFor(t, "the DM", func() bool { return laptop.sentCount() == 1 })
	mention := map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"}
	o.botEvent(t, "A0000002", "own-signing", "E3", mention)
	waitFor(t, "the mention", func() bool { return laptop.sentCount() == 2 })
	// A DM at the top is answered at the top, with a thread under it the agent's to choose; a mention is
	// answered in a thread under it.
	laptop.mu.Lock()
	dmText, mentionText := laptop.sent[0].Text, laptop.sent[1].Text
	laptop.mu.Unlock()
	if !strings.Contains(dmText, `cdrop reply slack:D0000ALX "..." (or cdrop reply slack:D0000ALX/1700000020.000000 "..." to answer in a thread`) {
		t.Fatalf("the DM was handed over as %q, want it answered at the top of the DM", dmText)
	}
	if !strings.Contains(mentionText, `cdrop reply slack:C0000DEP/1700000030.000000 "..."`) || strings.Contains(mentionText, "(or cdrop reply") {
		t.Fatalf("the mention was handed over as %q, want it answered in a thread under it", mentionText)
	}
	// A reply in that thread, without a mention, reaches it too; channel chatter does not.
	o.botEvent(t, "A0000002", "own-signing", "E4", map[string]any{"type": "message", "user": "U0000ALX", "text": "and?", "channel": "C0000DEP",
		"channel_type": "channel", "ts": "1700000031.000000", "thread_ts": "1700000030.000000"})
	waitFor(t, "the thread reply", func() bool { return laptop.sentCount() == 3 })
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
	waitFor(t, "the DM after restart", func() bool { return laptop.sentCount() == 4 })
	// Brought back for the same agent, it still hears the thread it was in.
	o.botEvent(t, "A0000002", "own-signing", "E7b", map[string]any{"type": "message", "user": "U0000ALX", "text": "still there?", "channel": "C0000DEP",
		"channel_type": "channel", "ts": "1700000033.000000", "thread_ts": "1700000030.000000"})
	waitFor(t, "the thread reply after restart", func() bool { return laptop.sentCount() == 5 })

	// Delete removes the app from Slack, and its events stop.
	bots(t, c, slack.BotsRequest{Op: "delete", Name: "Shipper"})
	if del := fs.called("apps.manifest.delete"); len(del) != 1 || del[0]["app_id"] != "A0000002" {
		t.Fatalf("delete %v", del)
	}
	if code := o.botEvent(t, "A0000002", "own-signing", "E8", dm); code != http.StatusNotFound {
		t.Fatalf("event after delete: %d", code)
	}
	if laptop.sentCount() != 5 {
		t.Fatalf("delivered %d, want 5", laptop.sentCount())
	}
	// Without a bot, the agent posts through the org app again.
	if _, err := c.Send(ctx, pool.SendRequest{Slack: "@alex", Text: "back", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if a := fs.auths("chat.postMessage"); a[len(a)-1] != "Bearer xoxb-secret" {
		t.Fatalf("after delete posted with %s", a[len(a)-1])
	}
}

// A bot made for a persistent agent by its name speaks for the one agent that has the name, by its full ID, so
// it speaks for no other made under the name later. There is none for a name no agent has.
func TestABotCanSpeakForAPersistentAgentByName(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	if err := o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Persistent: "ops"}).Bots[0]
	if made.Agent != ops {
		t.Fatalf("bot speaks for %q, want the persistent agent %q", made.Agent, ops)
	}
	err := o.c.Post(context.Background(), "slack/bots", slack.BotsRequest{Op: "create", Name: "Ghost", Persistent: "ghost"}, nil)
	if err == nil || !strings.Contains(err.Error(), "no agent agent-ghost") {
		t.Fatalf("a bot for a persistent agent there is not: %v", err)
	}
}

// What a person says to an agent's own bot is marked by that bot: handed over at once, and seen only when
// its agent takes the message in, which for an agent in the middle of something is later.
func TestAMessageToABotIsMarkedSeenByTheBotOnceItsAgentTakesItIn(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	laptop.mu.Lock()
	laptop.confirms = true
	laptop.mu.Unlock()
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	const ts = "1700000020.000000"
	o.botEvent(t, made.AppID, "own-signing", "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "ship it", "channel": "D0000ALX", "channel_type": "im", "ts": ts})
	waitFor(t, "the DM to reach the agent", func() bool { return laptop.sentCount() == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := fs.reactions("add", ts); len(got) != 1 || got[0] != "incoming_envelope" {
		t.Fatalf("reactions %v before the agent took it in, want only delivered", got)
	}

	laptop.takeIn("cc-00000001", "ship it")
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
	waitFor(t, "both to reach the agent", func() bool { return laptop.sentCount() == 3 })
	laptop.mu.Lock()
	laptop.agents = nil
	laptop.mu.Unlock()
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

// A persistent agent with a bot of its own is told what its tools take, as through the org's app: a DM at the
// top of the conversation is answered at the top, a reply in a DM's thread in that thread, and a mention in a
// thread under it.
func TestAPersistentAgentsBotAnswersADMAtTheTopAndAThreadInTheThread(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	if err := o.c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Persistent: "ops"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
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
	if got := said(t, o.c, ops, "tool message_slack: sent"); !strings.Contains(got, "sent to channel D0000ALX, at the top of the DM") {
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

// shot is a screenshot as Slack's events give it, with the private addresses agents must never be given.
func shot(name, mimetype string, size int) map[string]any {
	return map[string]any{"id": "F" + strings.ToUpper(name[:3]), "name": name, "mimetype": mimetype, "size": size,
		"url_private": "https://files.slack.com/files-pri/T1-F1/" + name, "url_private_download": "https://files.slack.com/files-pri/T1-F1/download/" + name}
}

// toldNoSecrets fails when what an agent was given names where Slack keeps a file or a token, or when the
// server asked Slack for a file: agents are told files were there, not given them.
func (o *staffed) toldNoSecrets(t *testing.T, given string) {
	t.Helper()
	for _, leak := range []string{"files.slack.com", "url_private", "xoxb-", "Bearer"} {
		if strings.Contains(given, leak) {
			t.Fatalf("the agent was given %q, which names %s", given, leak)
		}
	}
	o.slack.mu.Lock()
	defer o.slack.mu.Unlock()
	for _, c := range o.slack.calls {
		if strings.HasPrefix(c.Method, "files.") {
			t.Fatalf("the server called %s, want no file fetched", c.Method)
		}
	}
}

func TestAPersistentAgentsBotIsToldOfTheFilesADMCameWith(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	if err := o.c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Persistent: "ops"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}

	o.botEvent(t, made.AppID, "own-signing", "E1", map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "text": "this",
		"channel": "D0000ALX", "channel_type": "im", "ts": "1700000080.000000", "files": []any{shot("screen\nshot.png", "image/png", 245760)}})
	got := said(t, o.c, ops, "this\n\n[Attached on Slack:")
	if !strings.Contains(got, "screen shot.png (image/png, 240 KB). Agents can't open Slack attachments yet") {
		t.Fatalf("it was given %q, want the screenshot named, with its type and size, and said to be out of its reach", got)
	}
	o.toldNoSecrets(t, got)

	// A screenshot alone, which Slack gives no more than the ID of to an app that may not read files, is a
	// message all the same.
	o.botEvent(t, made.AppID, "own-signing", "E2", map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "text": "",
		"channel": "D0000ALX", "channel_type": "im", "ts": "1700000081.000000", "files": []any{map[string]any{"id": "F0000HID", "file_access": "check_file_info"}}})
	got = said(t, o.c, ops, "ts: 1700000081.000000")
	if !strings.HasSuffix(got, "\n\n[Attached on Slack: a file. Agents can't open Slack attachments yet: ask them for what you need from it as text.]") {
		t.Fatalf("it was given %q, want the file it can't see said to be there", got)
	}
	o.toldNoSecrets(t, got)
}

func TestTheAppsFrontAgentIsToldOfTheFilesADMCameWithAndNoMoreThanTenByName(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	var files []any
	for i := range 12 {
		files = append(files, shot(fmt.Sprintf("shot%02d.jpg", i), "image/jpeg", 2<<20))
	}
	o.slackEvent(t, "E1", map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "text": "what's wrong here?",
		"channel": "D0000ALX", "channel_type": "im", "ts": "1700000090.000000", "files": files})
	got := said(t, o.c, ops, "what's wrong here?")
	if !strings.Contains(got, "shot09.jpg (image/jpeg, 2.0 MB); and 2 more. Agents can't open") || strings.Contains(got, "shot10.jpg") {
		t.Fatalf("it was given %q, want ten files named and the rest counted", got)
	}
	o.toldNoSecrets(t, got)
}
