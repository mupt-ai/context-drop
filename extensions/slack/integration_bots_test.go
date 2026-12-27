package slack_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestAnAgentGetsItsOwnSlackBotFromCreateToDelete(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := t.Context()
	laptop.Mu.Lock()
	laptop.Confirms = true
	laptop.Mu.Unlock()

	require.NoError(t, c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil))
	if got := fs.called("tooling.tokens.rotate"); len(got) != 1 || got[0]["refresh_token"] != "xoxe-refresh-1" {
		t.Fatalf("rotate %v", got)
	}

	made := bots(t, c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0]
	if made.AppID != "A0000002" || made.Agent != "laptop/cc-00000001" || made.Installed || approvalOf(t, made.InstallURL).Query().Get("client_id") != "own-cid" {
		t.Fatalf("made %+v", made)
	}
	if a, upd := fs.auths("apps.manifest.create"), fs.called("apps.manifest.update"); len(a) != 2 || a[1] != "Bearer xoxe.xoxp-rotated" || len(upd) != 2 || !strings.Contains(upd[1]["manifest"].(string), o.Srv.URL+"/v1/slack/bots/events/A0000002") {
		t.Fatalf("create/update mismatch: auths=%v upd=%v", a, upd)
	}

	o.installOAuth(t, made.InstallURL)
	if l := bots(t, c, slack.BotsRequest{Op: "list"}); len(l.Bots) != 1 || !l.Bots[0].Installed {
		t.Fatalf("list %+v", l)
	}
	var raw []byte
	_ = o.Server.Store().EachExtension("slack", func(_ string, d json.RawMessage) error { raw = append(raw, d...); return nil })
	for _, secret := range []string{"xoxb-own", "own-signing", "xoxe.xoxp-rotated", "xoxe-refresh-2"} {
		require.That(t, !bytes.Contains(raw, []byte(secret)), "%s stored in the clear", secret)
	}

	// Agent posts via own bot token with no borrowed username.
	if _, err := c.Send(ctx, pool.SendRequest{To: "@alex", Text: "Ship?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if posts, auths := fs.called("chat.postMessage"), fs.auths("chat.postMessage"); auths[len(auths)-1] != "Bearer xoxb-own" || posts[len(posts)-1]["username"] != nil {
		t.Fatalf("posted with %s: %v", auths[len(auths)-1], posts[len(posts)-1])
	}

	// Signature verification, DM receipt reactions via bot token, mention formatting, thread follow-up, chatter filtering.
	const dmTS = "1700000020.000000"
	dm := msgEvent("U0000ALX", "D0000ALX", "yes", dmTS)
	require.Equal(t, o.botEvent(t, "A0000002", "signing", "E1", dm), http.StatusUnauthorized)
	o.botEvent(t, "A0000002", "own-signing", "E2", dm)
	waitFor(t, "DM delivered", func() bool { return laptop.SentCount() == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := fs.reactions("add", dmTS); len(got) != 1 || got[0] != "incoming_envelope" {
		t.Fatalf("DM reactions before TakeIn: %v", got)
	}
	laptop.TakeIn("cc-00000001", "yes")
	waitFor(t, "seen reaction", func() bool { return len(fs.reactions("add", dmTS)) == 2 && len(fs.reactions("remove", dmTS)) == 1 })
	if add, rem := fs.reactions("add", dmTS), fs.reactions("remove", dmTS); add[1] != "eyes" || rem[0] != "incoming_envelope" {
		t.Fatalf("DM reactions: add=%v remove=%v", add, rem)
	}
	for _, method := range []string{"reactions.add", "reactions.remove"} {
		if slices.ContainsFunc(fs.auths(method), func(a string) bool { return a != "Bearer xoxb-own" }) {
			t.Fatalf("%s used non-bot auth: %v", method, fs.auths(method))
		}
	}

	o.botEvent(t, "A0000002", "own-signing", "E3", map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
	waitFor(t, "mention", func() bool { return laptop.SentCount() == 2 })
	laptop.Mu.Lock()
	dmText, mentionText := laptop.Sent[0].Text, laptop.Sent[1].Text
	laptop.Mu.Unlock()
	if !strings.Contains(dmText, `cdrop send slack:D0000ALX "..." (or cdrop send slack:D0000ALX/1700000020.000000 "..." to answer in a thread`) ||
		!strings.Contains(mentionText, `cdrop send slack:C0000DEP/1700000030.000000 "..."`) || strings.Contains(mentionText, "(or cdrop send") {
		t.Fatalf("formatting mismatch: dm=%q mention=%q", dmText, mentionText)
	}
	o.botEvent(t, "A0000002", "own-signing", "E4", threadEvent("U0000ALX", "C0000DEP", "1700000030.000000", "and?", "1700000031.000000"))
	waitFor(t, "thread reply", func() bool { return laptop.SentCount() == 3 })
	o.botEvent(t, "A0000002", "own-signing", "E5", msgEvent("U0000ALX", "C0000DEP", "lunch?", "1700000032.000000"))

	// Rename, archive, restart (preserving thread routing), ended-agent notice, and delete (falling back to org app).
	bots(t, c, slack.BotsRequest{Op: "rename", Name: "Deployer", NewName: "Shipper"})
	if upd := fs.called("apps.manifest.update"); !strings.Contains(upd[len(upd)-1]["manifest"].(string), `"name":"Shipper"`) {
		t.Fatalf("rename manifest %v", upd[len(upd)-1])
	}
	bots(t, c, slack.BotsRequest{Op: "archive", Name: "Shipper"})
	o.botEvent(t, "A0000002", "own-signing", "E6", dm)
	waitFor(t, "archived notice", func() bool { return len(fs.posted("archived")) > 0 })
	bots(t, c, slack.BotsRequest{Op: "restart", Name: "Shipper"})
	o.botEvent(t, "A0000002", "own-signing", "E7", dm)
	waitFor(t, "DM after restart", func() bool { return laptop.SentCount() == 4 })
	o.botEvent(t, "A0000002", "own-signing", "E7b", threadEvent("U0000ALX", "C0000DEP", "1700000030.000000", "still there?", "1700000033.000000"))
	waitFor(t, "thread reply after restart", func() bool { return laptop.SentCount() == 5 })
	for _, seen := range []string{"status?", "and?", "yes", "still there?"} {
		laptop.TakeIn("cc-00000001", seen)
	}
	waitFor(t, "prior receipts settled", func() bool { return len(fs.reactions("remove", "1700000033.000000")) == 1 })

	// Agent ending with multiple unread DMs posts a single restart notice naming the bot.
	o.botEvent(t, "A0000002", "own-signing", "E7c", msgEvent("U0000ALX", "D0000ALX", "and the docs?", "1700000034.000000"))
	o.botEvent(t, "A0000002", "own-signing", "E7d", msgEvent("U0000ALX", "D0000ALX", "hello?", "1700000035.000000"))
	waitFor(t, "unread DMs", func() bool { return laptop.SentCount() == 7 })
	laptop.Mu.Lock()
	saved := laptop.AgentList
	laptop.AgentList = nil
	laptop.Mu.Unlock()
	waitFor(t, "ended notice", func() bool { return len(fs.posted("ended before it saw your message")) > 0 })
	time.Sleep(300 * time.Millisecond)
	if said := fs.posted("ended before it saw your message"); len(said) != 1 || !strings.Contains(said[0], `cdrop slack bots restart "Shipper"`) {
		t.Fatalf("ended notices: %q", said)
	}
	laptop.Mu.Lock()
	laptop.AgentList = saved
	laptop.Mu.Unlock()

	bots(t, c, slack.BotsRequest{Op: "delete", Name: "Shipper"})
	if del := fs.called("apps.manifest.delete"); len(del) != 1 || del[0]["app_id"] != "A0000002" {
		t.Fatalf("delete %v", del)
	}
	if code := o.botEvent(t, "A0000002", "own-signing", "E8", dm); code != http.StatusNotFound || laptop.SentCount() != 7 {
		t.Fatalf("after delete: code=%d delivered=%d", code, laptop.SentCount())
	}
	if _, err := c.Send(ctx, pool.SendRequest{To: "@alex", Text: "back", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if a := fs.auths("chat.postMessage"); a[len(a)-1] != "Bearer xoxb-secret" {
		t.Fatalf("after delete posted with %s", a[len(a)-1])
	}
}

func TestHireBotTerminalLifecycleAndReplyRouting(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	app := func(remove bool) []hires.HireApp {
		var out struct{ Apps []hires.HireApp }
		o.post(t, "agents/app", map[string]any{"name": "ops", "remove": remove}, &out)
		return out.Apps
	}
	mine := func() []slack.BotView { return bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots }

	if got := app(false); len(got) != 1 || got[0].Name != "" || got[0].Setup != "cdrop slack setup" || len(mine()) != 0 {
		t.Fatalf("before setup: %+v", got)
	}
	o.post(t, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil)
	if err := o.c.Post(t.Context(), "slack/bots", slack.BotsRequest{Op: "create", Name: "Ghost", Agent: "agent-ghost"}, nil); err == nil || !strings.Contains(err.Error(), "no agent agent-ghost") {
		t.Fatalf("ghost hire bot: %v", err)
	}
	for _, old := range []string{"hire", "persistent"} {
		err := o.c.Post(t.Context(), "slack/bots", map[string]string{"op": "create", "name": "Older", old: "ops"}, nil)
		require.That(t, err != nil && strings.Contains(err.Error(), "--agent agent-ops"), "legacy key %q: %v", old, err)
	}
	require.Equal(t, len(mine()), 0)

	if made := app(false); len(made) != 1 || !made[0].Made || made[0].Name != "ops" || made[0].Title != "Slack" || made[0].InstallURL == "" {
		t.Fatalf("made: %+v", made)
	}
	if all := mine(); len(all) != 1 || all[0].Agent != ops || all[0].Name != "ops" {
		t.Fatalf("bots: %+v, want %s", all, ops)
	}
	again := app(false)
	require.That(t, len(again) == 1 && !again[0].Made && again[0].Name == "ops" && again[0].InstallURL != "" && len(mine()) == 1, "asked again: %+v", again)
	o.installOAuth(t, again[0].InstallURL)
	if got := app(false); len(got) != 1 || got[0].Made || got[0].Name != "ops" || got[0].InstallURL != "" {
		t.Fatalf("after install: %+v", got)
	}

	appID := mine()[0].AppID
	answer := func(text string) (got map[string]any) {
		waitFor(t, "answer to "+text, func() bool {
			i := slices.IndexFunc(o.posts(), func(p map[string]any) bool { return p["text"] == "you said: "+text })
			if i >= 0 {
				got = o.posts()[i]
			}
			return got != nil
		})
		return got
	}
	o.botEvent(t, appID, "own-signing", "E1", msgEvent("U0000ALX", "D0000ALX", "hi", "1700000070.000000"))
	if got := answer("hi"); got["channel"] != "D0000ALX" || got["thread_ts"] != nil || o.slack.auths("chat.postMessage")[0] != "Bearer xoxb-own" {
		t.Fatalf("top-level DM: %v", got)
	}
	if _, got := o.slackTool(t, ops, "1700000070.000000", "message_slack"); !strings.Contains(got, "sent to channel D0000ALX, at the top of the DM") {
		t.Fatalf("tool result = %q", got)
	}
	o.botEvent(t, appID, "own-signing", "E2", threadEvent("U0000ALX", "D0000ALX", "1700000070.000000", "in a thread", "1700000071.000000"))
	if got := answer("in a thread"); got["thread_ts"] != "1700000070.000000" {
		t.Fatalf("DM thread answer: %v", got)
	}
	o.botEvent(t, appID, "own-signing", "E3", map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000072.000000"})
	if got := answer("@ops status?"); got["channel"] != "C0000DEP" || got["thread_ts"] != "1700000072.000000" {
		t.Fatalf("mention answer: %v", got)
	}

	bots(t, o.c, slack.BotsRequest{Op: "archive", Name: "ops"})
	if got := app(false); len(got) != 1 || got[0].Failed != "" || got[0].Name != "ops" || got[0].InstallURL != "" || len(mine()) != 1 || mine()[0].Archived {
		t.Fatalf("revived from archive: %+v / %+v", got, mine())
	}
	if got := app(true); len(got) != 1 || !got[0].Removed || got[0].Name != "ops" || len(mine()) != 0 {
		t.Fatalf("removed: %+v (%d left)", got, len(mine()))
	}
	require.Equal(t, len(app(true)), 0)
}

func TestAConfigurationTokenSlackRevokedIsRenewedOrAskedForAgain(t *testing.T) {
	_, fs, _, c := slackOrg(t)
	ctx := t.Context()
	require.NoError(t, c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil))
	revoke := func(token string, spent bool) {
		fs.mu.Lock()
		fs.revoked, fs.spent = token, spent
		fs.mu.Unlock()
	}

	revoke("xoxe.xoxp-rotated", false)
	made := bots(t, c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0]
	if auths, renewals := fs.auths("apps.manifest.create"), fs.called("tooling.tokens.rotate"); made.AppID == "" || auths[len(auths)-1] != "Bearer xoxe.xoxp-renewed" || len(renewals) != 2 || renewals[1]["refresh_token"] != "xoxe-refresh-2" {
		t.Fatalf("renewed create: %+v auths=%v renewals=%v", made, auths, renewals)
	}

	revoke("xoxe.xoxp-renewed", true)
	err := c.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: "Reviewer", Agent: "cc-00000001"}, nil)
	var perr *pool.Error
	require.That(t, errors.As(err, &perr) && perr.Code == slack.TokenLost && strings.Contains(perr.Message, "cdrop slack setup"), "spent refresh token: %v", err)
	var st slack.Status
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || st.BotsReady || st.AppID == "" {
		t.Fatalf("status %+v %v", st, err)
	}
	if have := bots(t, c, slack.BotsRequest{Op: "list"}).Bots; len(have) != 1 || have[0].Name != "Deployer" {
		t.Fatalf("existing bots lost: %+v", have)
	}

	revoke("", false)
	var again slack.SetupResult
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-3"}, &again); err != nil || !again.Kept || again.AppID != st.AppID {
		t.Fatalf("setup recovery: %+v %v", again, err)
	}
	if b := bots(t, c, slack.BotsRequest{Op: "create", Name: "Reviewer", Agent: "cc-00000001"}).Bots[0]; b.AppID == "" || b.AppID == made.AppID {
		t.Fatalf("bot after recovery: %+v", b)
	}
}

func pngOf(t *testing.T, img image.Image) []byte {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func pngBytes(t *testing.T) []byte { return pngOf(t, image.NewRGBA(image.Rect(0, 0, 3, 2))) }

func noisyPNG(t *testing.T) []byte {
	img, r := image.NewRGBA(image.Rect(0, 0, 1000, 800)), rand.New(rand.NewPCG(1, 2))
	for i := range img.Pix {
		img.Pix[i] = byte(r.Uint32())
	}
	return pngOf(t, img)
}

func shot(id, name, mimetype string, size int) map[string]any {
	return map[string]any{"id": id, "name": name, "mimetype": mimetype, "size": size,
		"url_private": "https://files.slack.com/files-pri/T1-" + id + "/" + name, "url_private_download": "https://files.slack.com/files-pri/T1-" + id + "/download/" + name}
}

func (o *staffed) upload(id, channel, mimetype string, size int, d fakeDownload, change ...func(map[string]any)) {
	path := "files-pri/T1-" + id + "/download"
	info := map[string]any{"id": id, "user": "U0000ALX", "mimetype": mimetype, "size": size, "ims": []any{channel}, "url_private_download": o.ext.API + "/" + path}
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

func toldNoSecrets(t *testing.T, given string) {
	t.Helper()
	for _, leak := range []string{"files.slack.com", "files-pri", "url_private", "xoxb-", "Bearer", "127.0.0.1"} {
		require.That(t, !strings.Contains(given, leak), "agent input %q leaked %s", given, leak)
	}
}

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

func TestHireBotAttachmentsAndFilesReadReapproval(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	o.ops(t)
	w := fakeWorkerOf(t, agents)
	o.post(t, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil)

	approve := func(link string) {
		if u := approvalOf(t, link); !slices.Contains(strings.Split(u.Query().Get("scope"), ","), "files:read") {
			t.Fatalf("install scope %q lacks files:read", u.Query().Get("scope"))
		}
		o.installOAuth(t, link)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Agent: "agent-ops"}).Bots[0]
	if m := o.slack.called("apps.manifest.create"); !strings.Contains(fmt.Sprint(m[len(m)-1]["manifest"]), "files:read") {
		t.Fatal("new bot manifest lacks files:read")
	}
	approve(made.InstallURL)
	if b := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0]; !b.Installed || b.Outdated {
		t.Fatalf("new bot: %+v", b)
	}

	shotPNG := pngBytes(t)
	want := []workerImage{{Data: base64.StdEncoding.EncodeToString(shotPNG), MimeType: "image/png", Name: "screen shot.png"}}
	given := fmt.Sprintf("[Attached on Slack, and given to you with this message: screen shot.png (image/png, %d bytes).]", len(shotPNG))
	o.upload("F0000SHO", "D0000ALX", "image/png", len(shotPNG), fakeDownload{Body: shotPNG})
	dm := func(id, text, ts string, files ...any) {
		ev := msgEvent("U0000ALX", "D0000ALX", text, ts)
		ev["subtype"], ev["files"] = "file_share", files
		o.botEvent(t, made.AppID, "own-signing", id, ev)
	}
	settled := func(ts string, wantFetches int) workerTurn {
		got := turnOf(t, w, "ts: "+ts)
		o.waitSettled(t)
		if f := o.fetched(); len(f) != wantFetches || slices.ContainsFunc(f, func(a string) bool { return a != "Bearer xoxb-own" }) {
			t.Fatalf("after %s fetched %v, want %d as own bot", ts, f, wantFetches)
		}
		return got
	}

	dm("E1", "this", "1700000080.000000", shot("F0000SHO", "screen\nshot.png", "image/png", len(shotPNG)))
	got := settled("1700000080.000000", 1)
	if !slices.Equal(got.Images, want) || !strings.HasSuffix(got.Text, "\n\nthis\n\n"+given) || !slices.Equal(o.slack.auths("files.info"), []string{"Bearer xoxb-own"}) {
		t.Fatalf("E1: text=%q images=%+v files.info=%v", got.Text, got.Images, o.slack.auths("files.info"))
	}
	toldNoSecrets(t, got.Text)

	dm("E2", "", "1700000081.000000", shot("F0000SHO", "screen\nshot.png", "image/png", len(shotPNG)), map[string]any{"id": "F0000HID", "file_access": "check_file_info"})
	if got = settled("1700000081.000000", 2); !slices.Equal(got.Images, want) || !strings.HasSuffix(got.Text, "\n\n"+given+"\n[Attached on Slack, which you can't open: a file. Ask them for what you need from it as text.]") {
		t.Fatalf("E2: text=%q images=%d", got.Text, len(got.Images))
	}

	ev := msgEvent("U0000ALX", "D0000ALX", "from outside", "1700000082.000000")
	ev["subtype"], ev["files"] = "file_share", []any{shot("F0000SHO", "shot.png", "image/png", len(shotPNG))}
	o.botEventFrom(t, made.AppID, "own-signing", map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": made.AppID, "event_id": "E3", "is_ext_shared_channel": true, "event": ev})
	if got = settled("1700000082.000000", 2); len(got.Images) != 0 || !strings.Contains(got.Text, "[Attached on Slack, which you can't open: shot.png") {
		t.Fatalf("Slack Connect: text=%q images=%d", got.Text, len(got.Images))
	}

	// Missing files:read marks bot Outdated; legacy bot without scopes gets one manifest update on re-approval, then fetches images.
	o.slack.mu.Lock()
	o.slack.noFiles = "xoxb-own"
	o.slack.mu.Unlock()
	dm("E4", "and this", "1700000083.000000", shot("F0000SHO", "shot.png", "image/png", len(shotPNG)))
	if got = settled("1700000083.000000", 2); len(got.Images) != 0 || !strings.Contains(got.Text, "could not be opened: shot.png (your Slack bot may not open files until it is approved again in Slack: `cdrop hire app ops` gives the link).") {
		t.Fatalf("missing files:read: text=%q images=%d", got.Text, len(got.Images))
	}
	if b := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0]; !b.Installed || !b.Outdated || b.InstallURL == "" {
		t.Fatalf("outdated bot: %+v", b)
	}
	var st map[string]any
	if err := o.Server.Store().UpdateExtension(t.Context(), "slack", "acme", &st, func() error {
		for _, b := range st["bots"].([]any) {
			delete(b.(map[string]any), "scopes")
			delete(b.(map[string]any), "asks")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if b := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0]; !b.Installed || !b.Outdated || b.InstallURL == "" {
		t.Fatalf("legacy bot: %+v", b)
	}
	again := bots(t, o.c, slack.BotsRequest{Op: "install", Name: "Ops"}).Bots[0]
	o.slack.mu.Lock()
	o.slack.noFiles = ""
	o.slack.mu.Unlock()
	updates := len(o.slack.called("apps.manifest.update"))
	approve(again.InstallURL)
	if m := o.slack.called("apps.manifest.update"); len(m) != updates+1 || !strings.Contains(fmt.Sprint(m[len(m)-1]["manifest"]), "files:read") {
		t.Fatal("manifest not updated with files:read")
	}
	if b := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0]; !b.Installed || b.Outdated || b.InstallURL != "" {
		t.Fatalf("re-approved bot: %+v", b)
	}
	approve(bots(t, o.c, slack.BotsRequest{Op: "install", Name: "Ops"}).Bots[0].InstallURL)
	require.Equal(t, len(o.slack.called("apps.manifest.update")), updates+1)
	dm("E5", "fixed", "1700000110.000000", shot("F0000SHO", "shot.png", "image/png", len(shotPNG)))
	if got = settled("1700000110.000000", 3); len(got.Images) != 1 || got.Images[0].Data != base64.StdEncoding.EncodeToString(shotPNG) {
		t.Fatalf("after re-approval: images=%d", len(got.Images))
	}
}

func TestOrgAppAttachmentValidationAndLimits(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	ops, w := o.ops(t), fakeWorkerOf(t, agents)
	var elsewhere atomic.Int32
	away := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(away.Close)

	// Non-image files are never fetched and capped at 10 named files.
	var pdfs []any
	for i := range 12 {
		pdfs = append(pdfs, shot(fmt.Sprintf("FP%06d", i), fmt.Sprintf("notes%02d.pdf", i), "application/pdf", 2<<20))
	}
	pdfEv := msgEvent("U0000ALX", "D0000ALX", "what's wrong here?", "1700000090.000000")
	pdfEv["subtype"], pdfEv["files"] = "file_share", pdfs
	o.slackEvent(t, "EPDF", pdfEv)
	if got := turnOf(t, w, "what's wrong here?"); !strings.Contains(got.Text, "notes09.pdf (application/pdf, 2.0 MB); and 2 more. Ask them") || strings.Contains(got.Text, "notes10.pdf") || len(got.Images) != 0 || len(o.slack.auths("files.info")) != 0 {
		t.Fatalf("PDF cap: %q images=%d files.info=%d", got.Text, len(got.Images), len(o.slack.auths("files.info")))
	}

	shotPNG, large := pngBytes(t), noisyPNG(t)
	huge := append(slices.Clone(shotPNG), make([]byte, 5<<20)...)
	for i, c := range []struct {
		name   string
		d      fakeDownload
		change func(map[string]any)
		want   string
	}{
		{"ok.png", fakeDownload{Body: shotPNG}, nil, ""},
		{"away.png", fakeDownload{Body: shotPNG}, func(f map[string]any) { f["url_private_download"] = away.URL + "/files-pri/T1-F/download" }, "Slack gave no address it may be fetched from"},
		{"moved.png", fakeDownload{Status: http.StatusFound, Location: away.URL + "/stolen"}, nil, "Slack would not give it"},
		{"page.png", fakeDownload{Body: []byte("<!DOCTYPE html><html>sign in</html>")}, nil, "only PNG and JPEG images are opened"},
		{"huge.png", fakeDownload{Body: huge}, nil, "it is larger than 5 MB"},
		{"big.png", fakeDownload{Body: shotPNG}, func(f map[string]any) { f["size"] = 6 << 20 }, "it is larger than 5 MB"},
		{"bobs.png", fakeDownload{Body: shotPNG}, func(f map[string]any) { f["user"] = "U0000BOB" }, "it is not a file this message came with"},
		{"theirs.png", fakeDownload{Body: shotPNG}, func(f map[string]any) { f["ims"] = []any{"D0000BOB"} }, "it is not a file this message came with"},
		{"large.png", fakeDownload{Body: large}, nil, ""},
	} {
		id, ts := fmt.Sprintf("F%07d", i), fmt.Sprintf("17000001%02d.000000", i)
		if c.change != nil {
			o.upload(id, "D0000ALX", "image/png", len(shotPNG), c.d, c.change)
		} else {
			o.upload(id, "D0000ALX", "image/png", len(shotPNG), c.d)
		}
		ev := msgEvent("U0000ALX", "D0000ALX", "look", ts)
		ev["subtype"], ev["files"] = "file_share", []any{shot(id, c.name, "image/png", len(shotPNG))}
		o.slackEvent(t, fmt.Sprintf("E%d", i), ev)
		got := turnOf(t, w, "ts: "+ts)
		toldNoSecrets(t, got.Text)
		require.That(t, !(c.want == "" && (len(got.Images) != 1 || got.Images[0].Data != base64.StdEncoding.EncodeToString(c.d.Body))), "%s: got %d images", c.name, len(got.Images))
		if c.want != "" && (len(got.Images) != 0 || !strings.Contains(got.Text, "could not be opened: "+c.name+" ("+c.want+")")) {
			t.Fatalf("%s: text=%q images=%d, want %q", c.name, got.Text, len(got.Images), c.want)
		}
		scope, saved := o.slackJournalEntry(t, ops, ts, "journal for "+ts, func(e slackJournalEntry) bool { return e.Role == "user" })
		require.That(t, scope == got.Scope && saved.Text == got.Text && slices.Equal(saved.Images, got.Images), "%s: journal mismatch", c.name)
	}
	if elsewhere.Load() != 0 || slices.ContainsFunc(o.fetched(), func(a string) bool { return a != "Bearer xoxb-secret" }) {
		t.Fatalf("off-host=%d fetched=%v", elsewhere.Load(), o.fetched())
	}
}

func TestScreenshotNotFetchedAfterBotUninstalled(t *testing.T) {
	o, w, resume := stallingStaff(t, true)
	ops, app, shotPNG := o.ops(t), o.ownBot(t, "ops"), pngBytes(t)
	o.upload("F0000SHO", "D0000ALX", "image/png", len(shotPNG), fakeDownload{Body: shotPNG})
	o.busy(t, w, ops)
	ev := msgEvent("U0000ALX", "D0000ALX", "this", "1700000101.000000")
	ev["files"] = []any{shot("F0000SHO", "shot.png", "image/png", len(shotPNG))}
	o.botEvent(t, app, "own-signing", "E2", ev)
	waitFor(t, "screenshot queued", func() bool {
		var n int
		return o.Server.Store().DB().QueryRow(`SELECT count(*) FROM receipts WHERE message LIKE ?`, "%/1700000101.000000/%").Scan(&n) == nil && n == 1
	})
	o.botEvent(t, app, "own-signing", "E3", map[string]any{"type": "app_uninstalled"})
	waitFor(t, "bot uninstalled", func() bool { return !bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0].Installed })
	resume()
	got := turnOf(t, w, "ts: 1700000101.000000")
	if len(got.Images) != 0 || !strings.Contains(got.Text, "could not be opened: shot.png (the Slack app that took the message is no longer installed)") || len(o.slack.auths("files.info"))+len(o.fetched()) != 0 {
		t.Fatalf("after uninstall: text=%q images=%d calls=%d", got.Text, len(got.Images), len(o.slack.auths("files.info"))+len(o.fetched()))
	}
}
