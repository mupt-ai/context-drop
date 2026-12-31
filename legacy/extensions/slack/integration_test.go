package slack_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/extensions/slack"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// fakeSlack is the slice of the Web API the server uses, recording every call.
type fakeSlack struct {
	mu    sync.Mutex
	calls []fakeCall
	ts    int
	apps  int  // apps made with apps.manifest.create
	stuck bool // apps.manifest.update fails
	// revoked is a configuration token Slack has revoked: what is asked of an app with it is refused, and
	// a renewal gives another. spent says Slack takes no refresh token either.
	revoked string
	spent   bool
	// missing is an app Slack no longer has (deleted on its page): asking for it is refused.
	missing string
	// iconError is what apps.icon.set answers, when it refuses.
	iconError string
	// typingError is what assistant.threads.setStatus answers, when it refuses.
	typingError string
	// avatar is what Slack's file host gives for a bot's picture; nil gives bytes that name it.
	avatar     []byte
	avatarGate <-chan struct{}
	// invited are the channels agents' own bots were invited to: conversations.info says a bot is a
	// member of those, and the org's app of none.
	invited []string
	// files are what files.info says of each file, by ID; downloads are what each path under /files-pri/
	// answers. A token in noFiles may not read files (it lacks files:read).
	files     map[string]map[string]any
	downloads map[string]fakeDownload
	noFiles   string
	// noCustomize refuses a post with its own name or picture, as for an install without chat:write.customize.
	noCustomize bool
	noReplies   bool
	// isolatedDMs mirrors Slack's app-scoped DM channels: the org app (xoxb-secret) owns D0... DMs
	// and a hire's own bot (xoxb-own) owns D1... DMs; the other app gets channel_not_found.
	isolatedDMs bool
	// granted is the scope an install grants, as oauth.v2.access lists it: by default with files:read, as bots
	// now ask for it; set, the grant of a bot made before they did.
	granted string
}

// fakeDownload is what Slack's file host answers for one file: its bytes, or a status and where it redirects.
type fakeDownload struct {
	Status   int
	Location string
	Body     []byte
}

// fakeFile is a file uploaded to the fake Slack.
type fakeFile struct {
	Name, Type string
	Data       []byte
}

type fakeCall struct {
	Method string
	Args   map[string]any
	Auth   string // the Authorization header
}

// auths lists the Authorization header of each call to method.
func (f *fakeSlack) auths(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c.Auth)
		}
	}
	return out
}

func (f *fakeSlack) called(method string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c.Args)
		}
	}
	return out
}

func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if pic, ok := strings.CutPrefix(r.URL.Path, "/avatars/"); ok {
		// Slack's file host, for a bot's picture: its bytes name it.
		w.Header().Set("Content-Type", "image/png")
		f.mu.Lock()
		avatar := f.avatar
		f.mu.Unlock()
		if avatar == nil {
			avatar = []byte("png " + pic)
		}
		_, _ = w.Write(avatar)
		return
	}
	method := strings.TrimPrefix(r.URL.Path, "/")
	if strings.HasPrefix(method, "files-pri/") {
		f.mu.Lock()
		f.calls = append(f.calls, fakeCall{Method: method, Auth: r.Header.Get("Authorization")})
		d, ok := f.downloads[method]
		f.mu.Unlock()
		switch {
		case !ok:
			http.NotFound(w, r)
		case d.Location != "":
			http.Redirect(w, r, d.Location, d.Status)
		default:
			_, _ = w.Write(d.Body)
		}
		return
	}
	args := map[string]any{}
	form := r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
	if form {
		_ = r.ParseForm()
		for k, v := range r.PostForm {
			args[k] = v[0]
		}
	} else if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		// An upload: its fields, and each file as its name, type and bytes.
		_ = r.ParseMultipartForm(8 << 20)
		for k, v := range r.MultipartForm.Value {
			args[k] = v[0]
		}
		for k, fh := range r.MultipartForm.File {
			f, _ := fh[0].Open()
			data, _ := io.ReadAll(f)
			f.Close()
			args[k] = fakeFile{Name: fh[0].Filename, Type: fh[0].Header.Get("Content-Type"), Data: data}
		}
	} else if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&args)
	}
	for k, v := range r.URL.Query() {
		args[k] = v[0]
	}
	f.mu.Lock()
	auth := r.Header.Get("Authorization")
	if method == "reactions.add" {
		duplicate := slices.ContainsFunc(f.calls, func(call fakeCall) bool {
			return call.Method == method && call.Auth == auth && call.Args["channel"] == args["channel"] && call.Args["timestamp"] == args["timestamp"] && call.Args["name"] == args["name"]
		})
		if duplicate {
			f.calls = append(f.calls, fakeCall{method, args, auth})
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "already_reacted"})
			return
		}
	}
	f.calls = append(f.calls, fakeCall{method, args, auth})
	if method == "conversations.replies" && f.noReplies {
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "thread_not_found"})
		return
	}
	f.ts++
	ts := "1700000000.00010" + string(rune('0'+f.ts%10))
	revoked, spent, missing, iconError, invited := f.revoked, f.spent, f.missing, f.iconError, slices.Clone(f.invited)
	if _, named := args["username"]; method == "chat.postMessage" && f.noCustomize && named {
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "missing_scope", "needed": "chat:write.customize"})
		return
	}
	if method == "apps.icon.set" && iconError != "" {
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": iconError})
		return
	}
	if method == "assistant.threads.setStatus" && f.typingError != "" {
		errCode := f.typingError
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": errCode})
		return
	}
	if (strings.HasPrefix(method, "apps.manifest.") || method == "apps.icon.set") && revoked != "" && r.Header.Get("Authorization") == "Bearer "+revoked {
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "token_revoked"})
		return
	}
	if method == "apps.manifest.export" && missing != "" && args["app_id"] == missing {
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "app_not_found"})
		return
	}
	if method == "apps.manifest.create" {
		f.apps++
	}
	appID, stuck, avatarGate, isolatedDMs := fmt.Sprintf("A%07d", f.apps), f.stuck, f.avatarGate, f.isolatedDMs
	f.mu.Unlock()
	user := map[string]any{"team_id": "T1", "id": "U0000ALX", "name": "alex", "profile": map[string]any{"display_name": "Alex"}}
	var out map[string]any
	switch method {
	case "users.list":
		out = map[string]any{"members": []any{user, map[string]any{"id": "U0000BOB", "name": "bob"}}}
	case "users.info":
		if args["user"] == "U0000BOT" {
			if avatarGate != nil {
				select {
				case <-avatarGate:
				case <-r.Context().Done():
					return
				}
			}
			// A bot's picture changes with each icon Slack takes.
			out = map[string]any{"user": map[string]any{"id": "U0000BOT", "is_bot": true,
				"profile": map[string]any{"image_72": fmt.Sprintf("http://%s/avatars/bot-%d_72.png", r.Host, len(f.called("apps.icon.set")))}}}
			break
		}
		out = map[string]any{"user": user}
	case "openid.connect.token":
		// A person signing in: the access token carries the code, so userInfo can tell whose it is.
		out = map[string]any{"access_token": "user-" + fmt.Sprint(args["code"])}
	case "openid.connect.userInfo":
		// "good" is someone in the org's workspace; anyone else is from another workspace.
		team := "T1"
		if r.Header.Get("Authorization") != "Bearer user-good" {
			team = "T-OTHER"
		}
		out = map[string]any{"sub": "U0000ALX", "name": "Alex", "https://slack.com/team_id": team}
	case "apps.manifest.create":
		out = map[string]any{"app_id": appID, "credentials": map[string]any{
			"client_id": "own-cid", "client_secret": "own-csecret", "signing_secret": "own-signing", "verification_token": "v"}}
	case "apps.manifest.export":
		// An app someone made by hand, with a scope and an event of its own.
		out = map[string]any{"manifest": map[string]any{
			"display_information": map[string]any{"name": "Their App"},
			"oauth_config":        map[string]any{"scopes": map[string]any{"bot": []any{"files:read"}}},
			"settings":            map[string]any{"event_subscriptions": map[string]any{"request_url": "https://old.example/events", "bot_events": []any{"reaction_added"}}},
		}}
	case "tooling.tokens.rotate":
		// As Slack does: this method reads its argument from a form only, and takes no token.
		if !form || r.Header.Get("Authorization") != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_arguments",
				"response_metadata": map[string]any{"messages": []string{"[ERROR] missing required field: refresh_token"}}})
			return
		}
		if spent {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_refresh_token"})
			return
		}
		token := "xoxe.xoxp-rotated"
		if revoked != "" {
			token = "xoxe.xoxp-renewed"
		}
		out = map[string]any{"token": token, "refresh_token": "xoxe-refresh-2", "team_id": "T1", "user_id": "U0000ALX",
			"exp": time.Now().Add(12 * time.Hour).Unix()}
	case "apps.manifest.update":
		if stuck {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_manifest"})
			return
		}
		out = map[string]any{}
	case "oauth.v2.access":
		f.mu.Lock()
		granted := cmp.Or(f.granted, "app_mentions:read,im:history,chat:write,files:read,reactions:read")
		f.mu.Unlock()
		out = map[string]any{"access_token": "xoxb-own", "bot_user_id": "U0000BOT", "authed_user": map[string]any{"id": "U0000ALX"},
			"team": map[string]any{"id": "T1", "name": "Acme"}, "scope": granted}
	case "files.info":
		f.mu.Lock()
		info, ok := f.files[fmt.Sprint(args["file"])]
		noFiles := f.noFiles != "" && r.Header.Get("Authorization") == "Bearer "+f.noFiles
		f.mu.Unlock()
		switch {
		case noFiles:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "missing_scope", "needed": "files:read"})
			return
		case !ok:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "file_not_found"})
			return
		}
		out = map[string]any{"file": info}
	case "conversations.list":
		channels := []any{map[string]any{"id": "C0000DEP", "name": "deploys"}}
		if r.Header.Get("Authorization") != "Bearer xoxb-secret" && slices.Contains(invited, "G0000WAR") {
			// A private channel shows only to those in it.
			channels = append(channels, map[string]any{"id": "G0000WAR", "name": "war-room"})
		}
		out = map[string]any{"channels": channels}
	case "conversations.open":
		ch := "D0000ALX"
		if isolatedDMs {
			u := fmt.Sprint(args["users"])
			prefix := "D0"
			if auth == "Bearer xoxb-own" {
				prefix = "D1"
			}
			if strings.HasPrefix(u, "U0") {
				ch = prefix + u[2:]
			} else {
				ch = prefix + "000ALX"
			}
		}
		out = map[string]any{"channel": map[string]any{"id": ch}}
	case "conversations.info":
		ch := fmt.Sprint(args["channel"])
		if isolatedDMs && ((strings.HasPrefix(ch, "D1") && auth != "Bearer xoxb-own") || (strings.HasPrefix(ch, "D0") && auth != "Bearer xoxb-secret")) {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "channel_not_found"})
			return
		}
		peer := strings.Replace(ch, "D", "U", 1)
		if isolatedDMs && strings.HasPrefix(ch, "D1") {
			peer = "U0" + ch[2:]
		}
		member := auth != "Bearer xoxb-secret" && slices.Contains(invited, ch)
		out = map[string]any{"channel": map[string]any{"id": ch, "is_member": member, "user": peer}}
	case "chat.postMessage":
		out = map[string]any{"channel": args["channel"], "ts": ts}
	case "conversations.replies", "conversations.history":
		ch := fmt.Sprint(args["channel"])
		if isolatedDMs && ((strings.HasPrefix(ch, "D1") && auth != "Bearer xoxb-own") || (strings.HasPrefix(ch, "D0") && auth != "Bearer xoxb-secret")) {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "channel_not_found"})
			return
		}
		msg := "ship it"
		if isolatedDMs {
			if strings.HasPrefix(ch, "D1") {
				msg = "bot ship it"
			} else if strings.HasPrefix(ch, "D0") {
				msg = "org ship it"
			}
		}
		out = map[string]any{"messages": []any{
			map[string]any{"ts": "1700000002.000000", "user": "U0000ALX", "text": msg},
			map[string]any{"ts": "1700000001.000000", "bot_id": "B1", "text": "may I ship?"},
		}}
	default:
		out = map[string]any{}
	}
	out["ok"] = true
	_ = json.NewEncoder(w).Encode(out)
}

// slackOrg is an org connected to a fake Slack workspace, with one laptop agent.
func slackOrg(t *testing.T) (*org, *fakeSlack, *fakeMachine, agentapi.Client) {
	o, fs, laptop, c, _ := slackOrgExt(t)
	return o, fs, laptop, c
}

func slackOrgExt(t *testing.T) (*org, *fakeSlack, *fakeMachine, agentapi.Client, *slack.Ext) {
	t.Helper()
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext := &slack.Ext{API: api.URL}
	o := newOrg(t, ext)
	connect(t, o.Org, ext, "acme")
	laptop := &fakeMachine{Name: "laptop", AgentList: []agentapi.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.Join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.Server.Agents("acme")) == 1 })
	return o, fs, laptop, c, ext
}

func (o *org) slackEvent(t *testing.T, id string, ev map[string]any) int {
	t.Helper()
	return o.slackEventTo(t, "/v1/slack/events/acme", "signing", id, ev)
}

// slackEventTo sends an event as the app with this signing secret, to the events path it uses.
func (o *org) slackEventTo(t *testing.T, path, secret, id string, ev map[string]any) int {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "team_id": "T1", "event_id": id, "event": ev})
	req, _ := http.NewRequest("POST", o.Srv.URL+path, bytes.NewReader(body))
	for k, v := range slack.Sign(secret, body, time.Now()) {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	requiretest.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

// restrict limits the org's agents to linked people, as `slack access restricted` does.
func restrict(t *testing.T, c agentapi.Client) {
	t.Helper()
	slackCommand(t, c, []string{"access", "restricted"})
}

func TestAgentAsksAPersonAndTheirThreadReplyComesBack(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	restrict(t, c)
	link(t, o, "U0000ALX", "u_alex", "Alex")
	out, err := c.Send(ctx, agentapi.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	thread := out.Results[0].ID
	requiretest.That(t, strings.HasPrefix(thread, "slack:C0000DEP/"), "send returned %q, want a thread in #deploys", thread)
	posted := fs.called("chat.postMessage")
	requiretest.That(t, len(posted) == 1 && strings.Contains(posted[0]["text"].(string), "laptop/cc-00000001"), "posted %v, want the message naming the agent", posted)
	ts := strings.TrimPrefix(thread, "slack:C0000DEP/")

	// A top-level channel message is pull-only: no agent hears it.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "unrelated", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000009.000000"})
	// Someone who is not linked replies in the thread: ignored.
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000BOB", "text": "sure", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000010.000000", "thread_ts": ts})
	// A linked person replies in the thread: pushed to the agent, once, though Slack retries.
	for range 2 {
		if code := o.slackEvent(t, "E3", map[string]any{"type": "message", "user": "U0000ALX", "text": "yes, ship it", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000011.000000", "thread_ts": ts}); code != http.StatusOK {
			t.Fatalf("event status %d", code)
		}
	}
	waitFor(t, "the reply to reach the agent", func() bool { return laptop.SentCount() == 1 })
	time.Sleep(100 * time.Millisecond)
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	requiretest.Equal(t, len(laptop.Sent), 1)
	got := laptop.Sent[0]
	requiretest.That(t, got.ID == "cc-00000001" && strings.Contains(got.Text, "yes, ship it") && strings.Contains(got.Text, thread) && got.From == "Alex on Slack", "agent got %+v", got)
}

func TestAThreadSaysOnceThatAnAgentEndedAndKeepsReachingTheRest(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	laptop.Mu.Lock()
	laptop.AgentList = append(laptop.AgentList, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.Mu.Unlock()
	out, err := c.Send(ctx, agentapi.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	thread := out.Results[0].ID
	if _, err := c.Send(ctx, agentapi.SendRequest{To: thread, Text: "I'm on it too", Agent: "cc-00000002"}); err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(thread, "slack:C0000DEP/")
	// Let the second agent's relay reach the first before it ends.
	waitFor(t, "the first agent to hear the second", func() bool { return laptop.SentCount() == 1 })
	// The first agent ends.
	laptop.Mu.Lock()
	laptop.AgentList = laptop.AgentList[1:]
	laptop.Mu.Unlock()

	notices := func() []string {
		var out []string
		for _, m := range fs.called("chat.postMessage") {
			if text := m["text"].(string); strings.Contains(text, "ended") {
				out = append(out, text)
			}
		}
		return out
	}
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "how's it going?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000040.000000", "thread_ts": ts})
	waitFor(t, "the notice that the agent ended", func() bool { return len(notices()) == 1 })
	if got := notices()[0]; !strings.Contains(got, "laptop/cc-00000001") || !strings.Contains(got, "other agents") {
		t.Fatalf("notice %q, want it to name the ended agent and say the others still hear", got)
	}
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "almost done?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000041.000000", "thread_ts": ts})
	waitFor(t, "both replies to reach the live agent", func() bool {
		laptop.Mu.Lock()
		defer laptop.Mu.Unlock()
		if len(laptop.Sent) != 3 {
			return false
		}
		return laptop.Sent[0].ID == "cc-00000001" && strings.Contains(laptop.Sent[0].Text, "I'm on it too") &&
			laptop.Sent[1].ID == "cc-00000002" && strings.Contains(laptop.Sent[1].Text, "how's it going?") &&
			laptop.Sent[2].ID == "cc-00000002" && strings.Contains(laptop.Sent[2].Text, "almost done?")
	})
	waitFor(t, "both replies to get a reaction", func() bool { return len(fs.called("reactions.add")) == 2 })
	requiretest.Equal(t, len(notices()), 1)

	// The last agent ends: the thread is told once, then goes quiet.
	laptop.Mu.Lock()
	laptop.AgentList = nil
	laptop.Mu.Unlock()
	waitFor(t, "the laptop to report the last agent gone", func() bool { return len(o.Server.Agents("acme")) == 0 })
	o.slackEvent(t, "E3", map[string]any{"type": "message", "user": "U0000ALX", "text": "hello?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000042.000000", "thread_ts": ts})
	waitFor(t, "the notice that no agent is left", func() bool { return len(notices()) == 2 })
	if got := notices()[1]; !strings.Contains(got, "laptop/cc-00000002") || !strings.Contains(got, "no agent") {
		t.Fatalf("notice %q, want it to say no agent is left", got)
	}
	posts := len(fs.called("chat.postMessage"))
	o.slackEvent(t, "E4", map[string]any{"type": "message", "user": "U0000ALX", "text": "anyone?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000043.000000", "thread_ts": ts})
	time.Sleep(200 * time.Millisecond)
	requiretest.Equal(t, len(fs.called("chat.postMessage")), posts)
}

func TestADMSaysOnceThatItsAgentEnded(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	out, err := c.Send(context.Background(), agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:D0000ALX/")
	laptop.Mu.Lock()
	laptop.AgentList = nil
	laptop.Mu.Unlock()
	ended := func() int {
		n := 0
		for _, m := range fs.called("chat.postMessage") {
			if strings.Contains(m["text"].(string), "has ended") {
				n++
			}
		}
		return n
	}
	// A reply in the thread the agent started, then one at the top of the DM: told once, not twice.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000050.000000", "thread_ts": ts})
	waitFor(t, "the notice that the agent ended", func() bool { return ended() == 1 })
	before := len(fs.called("chat.postMessage"))
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "hello?", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000051.000000"})
	time.Sleep(300 * time.Millisecond)
	requiretest.Equal(t, len(fs.called("chat.postMessage")), before)
	requiretest.Equal(t, ended(), 1)
}

func TestDMGoesToTheAgentThatOpenedIt(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	ctx := context.Background()
	link(t, o, "U0000ALX", "u_alex", "Alex")
	_, err := c.Send(ctx, agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	// A top-level DM reply, not in the thread, still reaches the agent that opened the DM.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"})
	waitFor(t, "the DM to reach the agent", func() bool { return laptop.SentCount() == 1 })
}

func TestUnlinkedPeopleAreToldInsteadOfReachingAgentsWhenRestricted(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	restrict(t, c)
	_, err := c.Send(context.Background(), agentapi.SendRequest{To: "@alex", Text: "hi", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "hello?", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000030.000000"})
	waitFor(t, "a notice to the unlinked person", func() bool { return len(fs.called("chat.postMessage")) == 2 })
	requiretest.Equal(t, laptop.SentCount(), 0)
}

// A person links their Slack account from the console: they sign in with Slack, in the org's own workspace, and
// open the test message Slack brings them. What they then say on Slack is a person's own words, and a message to
// them reaches them there; what anyone else in the workspace says is nobody's the org knows.
func TestAPersonLinksTheirSlackAccountFromTheConsole(t *testing.T) {
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext := &slack.Ext{API: api.URL}
	l := newLab(t, ext)
	connect(t, l.Org, ext, "lab")
	desk := &fakeMachine{Name: "laptop", AgentList: []agentapi.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "")}}
	c := l.Add(l.Invite(l.Ada), desk, agentapi.AcceptOrg)
	waitFor(t, "the laptop's agents", func() bool { return len(l.Server.Agents("lab")) == 1 })
	// People sign in through the org's own app.
	if err := ext.SetupForm(context.Background(), "lab", "Ada", map[string]string{"refresh_token": "xoxe-refresh-1"}); err != nil {
		t.Fatal(err)
	}
	signIn := func(code string) *url.URL {
		t.Helper()
		var at struct{ URL string }
		if status := l.Ada.Call("POST", "connections/slack/items/account/connect?org=lab", true, nil, &at); status != http.StatusOK || !strings.Contains(at.URL, "slack.com/openid/connect/authorize") {
			t.Fatalf("connect: %d %s", status, at.URL)
		}
		u, _ := url.Parse(at.URL)
		return providerReturns(t, l.Ada, l.Srv.URL+"/v1/slack/oauth", url.Values{"code": {code}, "state": {u.Query().Get("state")}})
	}
	if at := signIn("elsewhere"); !strings.HasSuffix(at.Fragment, "=workspace") || len(fs.called("chat.postMessage")) != 0 {
		t.Fatalf("signing in to another workspace: %s", at)
	}
	if at := signIn("good"); !strings.HasSuffix(at.Fragment, "=connected") {
		t.Fatalf("signing in: %s", at)
	}
	sent := fs.called("chat.postMessage")
	if len(sent) != 1 || sent[0]["channel"] != "D0000ALX" {
		t.Fatalf("the test message = %v", sent)
	}
	_, token, _ := strings.Cut(sent[0]["text"].(string), "/reached/")
	token, _, _ = strings.Cut(token, "\n")

	say := func(id, text string) agentapi.LocalSend {
		t.Helper()
		before := desk.SentCount()
		if _, err := c.Send(context.Background(), agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
			t.Fatal(err)
		}
		(&org{l.Org}).slackEventTo(t, "/v1/slack/events/lab", "signing", id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"})
		waitFor(t, "the DM to reach the agent", func() bool { return desk.SentCount() == before+1 })
		return desk.Sent[before]
	}
	if got := say("E1", "us-east"); got.Origin.Human || !strings.Contains(got.Text, "your org does not know, Alex") {
		t.Errorf("before the test message is opened: %+v %+v", got, got.Origin)
	}
	if code := l.Ada.Call("POST", "reached/"+token, true, nil, nil); code != http.StatusOK {
		t.Fatalf("opening the test message: %d", code)
	}
	if got := say("E2", "us-west"); !got.Origin.Human || !strings.Contains(got.Text, "from a person in your org, Alex") {
		t.Errorf("once it is: %+v %+v", got, got.Origin)
	}
	res, err := c.Send(context.Background(), agentapi.SendRequest{To: "ada", Text: "shipped", Agent: "cc-00000001"})
	if err != nil || res.Results[0].Via != "slack" {
		t.Errorf("a message to Ada: %+v, %v", res, err)
	}
	// An account is one in this workspace: with another in its place it is nobody's.
	if err := ext.Connect(slack.Workspace{Org: "lab", TeamID: "T2", TeamName: "Elsewhere"}, "xoxb-secret"); err != nil {
		t.Fatal(err)
	}
	if res, err := c.Send(context.Background(), agentapi.SendRequest{To: "ada", Text: "shipped"}); err != nil || res.Results[0].Delivered {
		t.Errorf("a message to Ada after the org moved to another workspace: %+v, %v", res, err)
	}
}

// Who reaches agents from Slack, and what becomes of what they say, is an owner's to change: a machine's command
// changes nothing until one approves it, on a page that says what would be so.
func TestAnOwnerApprovesWhoReachesAgentsFromSlack(t *testing.T) {
	ext := &slack.Ext{}
	l := newLab(t, ext)
	connect(t, l.Org, ext, "lab")
	c := l.Add(l.Invite(l.Bob), &fakeMachine{Name: "bobbox"}, agentapi.AcceptOrg)
	for _, change := range []struct {
		args []string
		on   []string
		says string
	}{
		{[]string{"access", "restricted"}, nil, "only people who linked their account reach agents"},
		{[]string{"access", "open"}, nil, "anyone in the workspace reaches agents"},
		{[]string{"mode"}, []string{"auto"}, "a copy of an agent answers questions right away"},
	} {
		status := func() (st slack.Status) {
			if err := c.Post(context.Background(), "slack/status", struct{}{}, &st); err != nil {
				t.Fatal(err)
			}
			return st
		}
		before := status()
		approval, done := asking(t, c.Client, func(c agentapi.Client) error {
			return c.Post(context.Background(), "extensions/slack/command", map[string]any{"command": change.args, "args": change.on}, nil)
		})
		var page struct {
			Action    string `json:"action"`
			Subject   string `json:"subject"`
			CanDecide bool   `json:"can_decide"`
		}
		l.Bob.Call("GET", "approval?code="+approval.Code, true, nil, &page)
		if page.Action != "slack.access" || !strings.Contains(page.Subject, change.says) || page.CanDecide || status() != before {
			t.Errorf("slack %v: a member is asked %+v, with the org %+v", change.args, page, status())
		}
		if code := decide(l.Ada, approval, true); code != http.StatusNoContent {
			t.Fatalf("Ada approves: %d", code)
		}
		if err := <-done; err != nil || status() == before {
			t.Fatalf("slack %v once approved: %v, with the org %+v", change.args, err, status())
		}
	}
}

func TestAModWithOnlySlackCanPostToPeople(t *testing.T) {
	o, fs, _, _ := slackOrg(t)
	w := modSend(o, []string{"slack"}, `{"to":"#deploys","text":"standup"}`)
	requiretest.Equal(t, w.Code, http.StatusOK)
	var out agentapi.SendResponse
	err := json.Unmarshal(w.Body.Bytes(), &out)
	requiretest.That(t, err == nil && len(out.Results) == 1 && out.Results[0].TS != "", "result %s, want the posted message's timestamp", w.Body)
	requiretest.Equal(t, len(fs.called("chat.postMessage")), 1)
	// Slack does not open agents to it: messaging an agent still needs send.
	if w := modSend(o, []string{"slack"}, `{"target":{"id":"laptop/cc-00000001"},"text":"hi"}`); w.Code != http.StatusForbidden {
		t.Fatalf("a slack-only mod messaging an agent: %d, want 403", w.Code)
	}
	// And send alone does not open Slack.
	if w := modSend(o, []string{"send"}, `{"to":"#deploys","text":"hi"}`); w.Code != http.StatusForbidden {
		t.Fatalf("a send-only mod posting to Slack: %d, want 403", w.Code)
	}
}

func TestEventsNeedSlacksSignature(t *testing.T) {
	o, _, _, _ := slackOrg(t)
	resp, err := http.Post(o.Srv.URL+"/v1/slack/events/acme", "application/json", strings.NewReader(`{"type":"url_verification","challenge":"x"}`))
	requiretest.NoError(t, err)
	resp.Body.Close()
	requiretest.Equal(t, resp.StatusCode, http.StatusUnauthorized)
}

func TestSlackReadIsOldestFirstAndMarksTheApp(t *testing.T) {
	_, _, _, c := slackOrg(t)
	res, err := slackRead(context.Background(), c, slack.ReadRequest{Target: "#deploys"})
	requiretest.NoError(t, err)
	requiretest.That(t, len(res.Messages) == 2 && res.Messages[0].Bot && res.Messages[1].Name == "Alex", "read %+v", res.Messages)
}

func TestSlackAPIRefusesAdminMethods(t *testing.T) {
	for _, m := range []string{"admin.users.remove", "auth.revoke", "chat.delete", "apps.uninstall"} {
		if slack.MethodAllowed(m) {
			t.Errorf("%s is allowed", m)
		}
	}
	for _, m := range []string{"chat.postMessage", "reactions.add", "conversations.history", "users.info"} {
		if !slack.MethodAllowed(m) {
			t.Errorf("%s is refused", m)
		}
	}
}

func TestBotTokenIsSealedAtRest(t *testing.T) {
	o, _, _, _ := slackOrg(t)
	var raw []byte
	_ = o.Server.Store().EachExtension("slack", func(_ string, data json.RawMessage) error { raw = append(raw, data...); return nil })
	requiretest.That(t, len(raw) != 0 && !bytes.Contains(raw, []byte("xoxb-secret")), "the bot token is stored in the clear")
}

func TestAnyoneInTheWorkspaceReachesAgentsByDefault(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	// Nobody is linked, and the org is not restricted.
	_, err := c.Send(context.Background(), agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"})
	waitFor(t, "an unlinked teammate's DM to reach the agent", func() bool { return laptop.SentCount() == 1 })
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	if got := laptop.Sent[0]; !strings.Contains(got.Text, "us-east") || got.From != "Alex on Slack" {
		t.Fatalf("agent got %+v", got)
	}
}

func TestEachAgentPostsToSlackUnderItsOwnName(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	named := agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T11:00:00Z")
	named.Name = "release   checklist"
	laptop.Mu.Lock()
	laptop.AgentList = append(laptop.AgentList, named)
	laptop.Mu.Unlock()
	waitFor(t, "both agents", func() bool { return len(o.Server.Agents("acme")) == 2 })

	for _, id := range []string{"cc-00000001", "cc-00000002"} {
		_, err := c.Send(ctx, agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: id})
		requiretest.NoError(t, err)
	}
	if _, err := c.Send(ctx, agentapi.SendRequest{To: "#deploys", Text: "Deployed.", From: "alex"}); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range fs.called("chat.postMessage") {
		names = append(names, fmt.Sprint(p["username"]))
	}
	want := []string{"claude cc-00000001 (laptop)", "release checklist (laptop)", "alex@laptop"}
	requiretest.That(t, strings.Join(names, "|") == strings.Join(want, "|"), "posted as %q, want %q", names, want)
}

func TestAnAgentPostsUnderItsHarnesssIcon(t *testing.T) {
	o, fs, _, c := slackOrg(t)
	ctx := context.Background()
	o.Server.PublicURL = "https://ctx.example.com" // Slack fetches icons only from a public server
	if _, err := c.Send(ctx, agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(ctx, agentapi.SendRequest{To: "#deploys", Text: "Deployed.", From: "alex"}); err != nil {
		t.Fatal(err)
	}
	posted := fs.called("chat.postMessage")
	icon, _ := posted[0]["icon_url"].(string)
	if !strings.HasPrefix(icon, "https://ctx.example.com/v1/slack/icons/claude.png") {
		t.Fatalf("agent posted with icon %q", icon)
	}
	if _, ok := posted[1]["icon_url"]; ok {
		t.Fatalf("a person posted with icon %v; want the app's", posted[1]["icon_url"])
	}
	// Slack fetches the icon from the server.
	resp, err := http.Get(o.Srv.URL + strings.TrimPrefix(icon, "https://ctx.example.com"))
	requiretest.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" || !bytes.HasPrefix(body, []byte("\x89PNG")) {
		t.Fatalf("icon: %s %s, %d bytes", resp.Status, resp.Header.Get("Content-Type"), len(body))
	}
}

// An agent posts under its harness's picture even on a machine with a photo. A harness with no picture
// here posts under its machine's photo, from an address Slack can fetch without signing in, which works
// only while the machine shows that photo.
func TestAnAgentPostsUnderItsHarnessBeforeItsMachinesPhoto(t *testing.T) {
	o, fs, _, c := slackOrg(t)
	o.Server.PublicURL = "https://ctx.example.com"
	fetch := func(path string) (int, []byte) {
		t.Helper()
		resp, err := http.Get(o.Srv.URL + path)
		requiretest.NoError(t, err)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}
	post := func(agent string) string {
		t.Helper()
		_, err := c.Send(context.Background(), agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: agent})
		requiretest.NoError(t, err)
		posted := fs.called("chat.postMessage")
		icon, _ := posted[len(posted)-1]["icon_url"].(string)
		return strings.TrimPrefix(icon, "https://ctx.example.com")
	}

	p := picture(t, "png", 8, 8, color.RGBA{10, 120, 60, 255})
	requiretest.NoError(t, o.Server.Store().SetMachinePhotoBytes("acme", "laptop", p))
	if icon := post("cc-00000001"); !strings.HasPrefix(icon, "/v1/slack/icons/claude.png") {
		t.Fatalf("Claude posted with icon %q, want Claude's", icon)
	}
	photo := post("zz-00000001")
	requiretest.That(t, strings.HasPrefix(photo, "/v1/photos/machines/"), "an agent of no known harness posted with icon %q, want its machine's photo", photo)
	if code, body := fetch(photo); code != http.StatusOK || len(body) == 0 {
		t.Fatalf("Slack fetching the photo: %d, %d bytes", code, len(body))
	}
	// Changing the address, to name another machine or sign it anew, finds nothing.
	body, _, _ := strings.Cut(strings.TrimPrefix(photo, "/v1/photos/machines/"), ".")
	forged := "/v1/photos/machines/" + body + "." + strings.Repeat("A", 43)
	if code, _ := fetch(forged); code != http.StatusNotFound {
		t.Errorf("a forged address: %d", code)
	}

	// A machine back to its computer has no photo to post under, and its old one is gone.
	requiretest.NoError(t, o.Server.Store().RemoveMachinePhoto("acme", "laptop"))
	requiretest.Equal(t, post("zz-00000001"), "")
	if code, _ := fetch(photo); code != http.StatusNotFound {
		t.Errorf("the photo the machine no longer shows: %d", code)
	}
}

// An install from before the app asked for chat:write.customize still posts an agent's message, under the
// app's own name and picture, with the footer naming the agent.
func TestAnInstallThatMayNotCustomizePostsUnderTheAppsName(t *testing.T) {
	o, fs, _, c := slackOrg(t)
	o.Server.PublicURL = "https://ctx.example.com"
	fs.mu.Lock()
	fs.noCustomize = true
	fs.mu.Unlock()
	_, err := c.Send(context.Background(), agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	posted := fs.called("chat.postMessage")
	requiretest.That(t, len(posted) == 2 && posted[0]["username"] != nil && posted[0]["icon_url"] != nil, "posts: %v; want one refused with a name and picture, then one without", posted)
	last := posted[1]
	requiretest.That(t, last["username"] == nil && last["icon_url"] == nil && strings.Contains(fmt.Sprint(last["text"]), "agent `laptop/cc-00000001`"), "posted again as %v", last)
}

func TestAnOrgMakesItsOwnSlackAppFromOneToken(t *testing.T) {
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext := &slack.Ext{API: api.URL}
	o := newOrg(t, ext)
	laptop := &fakeMachine{Name: "laptop", AgentList: []agentapi.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.Join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.Server.Agents("acme")) == 1 })
	ctx := context.Background()

	if err := c.Post(ctx, "extensions/slack/command", map[string]any{"command": []string{"install"}}, nil); err == nil || !strings.Contains(err.Error(), "slack setup") {
		t.Fatalf("install with no app: %v, want a pointer to slack setup", err)
	}
	var made slack.SetupResult
	requiretest.NoError(t, c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, &made))
	// The app is made without events, then pointed at the org's events URL once its secret is saved.
	created, updated := fs.called("apps.manifest.create"), fs.called("apps.manifest.update")
	requiretest.That(t, len(created) == 1 && len(updated) == 1 && fs.auths("apps.manifest.create")[0] == "Bearer xoxe.xoxp-rotated", "create %v, update %v", created, updated)
	if m := created[0]["manifest"].(string); !strings.Contains(m, `"name":"Acme Agents"`) || strings.Contains(m, "event_subscriptions") {
		t.Fatalf("created with manifest %s", m)
	}
	if m := updated[0]["manifest"].(string); updated[0]["app_id"] != "A0000001" || !strings.Contains(m, o.Srv.URL+"/v1/slack/events/acme") {
		t.Fatalf("updated %v", updated[0])
	}
	if made.AppID != "A0000001" || made.Name != "Acme Agents" || !strings.Contains(made.InstallURL, "client_id=own-cid") ||
		made.SettingsURL != "https://api.slack.com/apps/A0000001/general" {
		t.Fatalf("setup returned %+v", made)
	}

	// Approving the install trades the code with the org's own app.
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install callback %d: %s", code, page)
	}
	if got := fs.auths("oauth.v2.access"); len(got) != 1 || got[0] != "Basic "+base64.StdEncoding.EncodeToString([]byte("own-cid:own-csecret")) {
		t.Fatalf("oauth.v2.access auth %v, want the org's app", got)
	}
	var st slack.Status
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || !st.Installed || st.AppName != "Acme Agents" || st.InstalledAt.IsZero() {
		t.Fatalf("status %+v %v", st, err)
	}

	// Events come to the org's own URL, signed with its app's secret.
	if _, err := c.Send(ctx, agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	dm := map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east1", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"}
	requiretest.Equal(t, o.slackEventTo(t, "/v1/slack/events/acme", "signing", "E1", dm), http.StatusUnauthorized)
	requiretest.Equal(t, o.slackEventTo(t, "/v1/slack/events/acme", "own-signing", "E2", dm), http.StatusOK)
	waitFor(t, "the DM to reach the agent", func() bool { return laptop.SentCount() == 1 })

	// Its secrets are sealed at rest, and uninstalling keeps the app so it can be installed again.
	var raw []byte
	_ = o.Server.Store().EachExtension("slack", func(_ string, data json.RawMessage) error { raw = append(raw, data...); return nil })
	requiretest.That(t, !bytes.Contains(raw, []byte("own-csecret")) && !bytes.Contains(raw, []byte("own-signing")), "the app's secrets are stored in the clear")
	slackCommand(t, c, []string{"disconnect"})
	if again := slackCommand(t, c, []string{"install"})[0]; !strings.Contains(again.URL, "client_id=own-cid") {
		t.Fatalf("install after disconnecting: %q", again.URL)
	}
}

func TestSetupRefusesWhatIsNotAConfigurationToken(t *testing.T) {
	_, fs, _, c := slackOrg(t)
	err := c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxb-bot-token"}, nil)
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "configuration token") && len(fs.called("apps.manifest.create")) == 0, "setup with a bot token: %v", err)
}

func TestASetupSlackCannotFinishLeavesTheOrgOnItsApp(t *testing.T) {
	_, fs, _, c := slackOrg(t)
	ctx := context.Background()
	requiretest.NoError(t, c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil))
	fs.mu.Lock()
	fs.stuck = true
	fs.mu.Unlock()
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", New: true}, nil); err == nil || !strings.Contains(err.Error(), "A0000002") {
		t.Fatalf("setup whose app could not be finished: %v", err)
	}
	var st slack.Status
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || st.AppID != "A0000001" {
		t.Fatalf("status %+v %v, want the org still on its first app", st, err)
	}
}

// A workspace whose token the server can no longer read is not shown as never connected, with a
// command that would not help.
func TestTheConsoleSaysWhenTheSlackTokenCannotBeRead(t *testing.T) {
	o, _, _, _, ext := slackOrgExt(t)
	o.Server.Store().SetSealKey("another-key")
	sum := ext.Summary(context.Background(), "acme")
	requiretest.That(t, !sum.Connected && sum.Setup == "" && !sum.Connect && strings.Contains(sum.Detail, "can't read its Slack token"), "summary with an unreadable token: %+v", sum)
}

// slackMode sets what people's messages to agents become, as `slack mode` does.
func slackMode(t *testing.T, c agentapi.Client, mode string) {
	t.Helper()
	slackCommand(t, c, []string{"mode"}, mode)
}

func TestAQuestionInAutoModeIsAnsweredInTheThreadWithoutInterruptingTheAgent(t *testing.T) {
	o, fs, laptop, c, ext := slackOrgExt(t)
	ext.Classify = func(context.Context, string) (bool, error) { return true, nil }
	slackMode(t, c, slack.ModeAuto)
	out, err := c.Send(context.Background(), agentapi.SendRequest{To: "#deploys", Text: "Shipping v2", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:C0000DEP/")
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "which region?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000011.000000", "thread_ts": ts})
	waitFor(t, "the answer in the thread", func() bool { return len(fs.called("chat.postMessage")) == 2 })
	answer := fs.called("chat.postMessage")[1]
	if answer["thread_ts"] != ts || answer["username"] != "claude cc-00000001 (laptop)" || !strings.Contains(answer["text"].(string), "which region?") {
		t.Fatalf("answer posted as %v", answer)
	}
	if laptop.AskedCount() != 1 || laptop.SentCount() != 0 {
		t.Fatalf("asked %d, sent %d; want one ask and nothing queued", laptop.AskedCount(), laptop.SentCount())
	}
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "which zone?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000012.000000", "thread_ts": ts})
	waitFor(t, "the second question", func() bool { return laptop.AskedCount() == 2 })
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	if q := laptop.Asked[1].Question; !strings.Contains(q, "which zone?") || !strings.HasSuffix(q, "Your answer is posted to them on Slack as written.") {
		t.Fatalf("the copy was asked %q", q)
	}
}

func TestAutoModeAsksQuestionsAndQueuesTasks(t *testing.T) {
	o, fs, laptop, c, ext := slackOrgExt(t)
	ext.Classify = func(_ context.Context, text string) (bool, error) { return strings.HasSuffix(text, "?"), nil }
	slackMode(t, c, slack.ModeAuto)
	if _, err := c.Send(context.Background(), agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "how far along are you?", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"})
	waitFor(t, "the question to be asked", func() bool { return laptop.AskedCount() == 1 && len(fs.called("chat.postMessage")) == 2 })
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "use us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000021.000000"})
	waitFor(t, "the task to be queued", func() bool { return laptop.SentCount() == 1 })
	requiretest.Equal(t, laptop.AskedCount(), 1)
}

func TestAutoModeWithoutAClassifierQueuesEverything(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	slackMode(t, c, slack.ModeAuto)
	_, err := c.Send(context.Background(), agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "how far along are you?", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"})
	waitFor(t, "the message to be queued", func() bool { return laptop.SentCount() == 1 })
	requiretest.Equal(t, laptop.AskedCount(), 0)
}

func TestTheConsoleSaysAutoModeQueuesEverythingWithoutAKey(t *testing.T) {
	o, _, _, c := slackOrg(t)
	slackMode(t, c, slack.ModeAuto)
	for _, s := range o.Server.Extensions {
		sum, ok := s.(sdk.Summarizer)
		if !ok {
			continue
		}
		for _, f := range sum.Summary(context.Background(), "acme").Facts {
			requiretest.That(t, !(f.Label == "Messages to Agents" && f.Value != "Queued (Auto Needs OPENAI_API_KEY)"), "console says %q", f.Value)
			requiretest.That(t, !(f.Label == "Channel Messages Nobody Tagged" && f.Value != "Not Heard"), "console says hires' channels are %q", f.Value)
		}
	}
}
