package orgserver

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/persistent"
)

// A persistent agent has a picture of its own, which whoever changes the agent puts up and takes down in
// the console, and everyone in the org sees beside it. Until it has one, the console has the picture its
// Slack bot shows, as Slack says it, and nothing is sent to Slack for it.
func TestAPersistentAgentsPictureIsPutUpByWhoeverChangesIt(t *testing.T) {
	l, _, fs, _, _ := staffedLab(t)
	slackWithBots(t, l, "ops")
	// Setting Slack up may give the org's own app an icon: only what comes after counts.
	made := len(fs.called("apps.icon.set"))
	at := func(b *browser, name string) string { return "?org=lab&at=" + url.QueryEscape(madeAt(t, b, name)) }
	face := picture(t, "png", 900, 900, color.RGBA{R: 200, G: 80, B: 40, A: 255})

	ops := consoleAgents(t, l.ada)["ops"]
	if ops.Photo != "" || ops.Sources[0].Apps[0].Icon == "" {
		t.Fatalf("ops before it has a picture: photo %q, bot %+v, want none and its bot's from Slack", ops.Photo, ops.Sources[0].Apps[0])
	}

	for _, c := range []struct {
		what string
		who  *browser
		path string
		raw  []byte
		code int
	}{
		{"a member, the org's agent", l.bob, "agents/ops/photo" + at(l.bob, "ops"), face, http.StatusForbidden},
		{"an owner, a person's own agent", l.ada, "agents/bob/photo" + at(l.ada, "bob"), face, http.StatusForbidden},
		{"a page drawn before the agent was made again", l.ada, "agents/ops/photo?org=lab&at=2001-01-01T00:00:00Z", face, http.StatusConflict},
		{"no time it was made", l.ada, "agents/ops/photo?org=lab", face, http.StatusConflict},
		{"an agent there is none of", l.ada, "agents/nobody/photo?org=lab", face, http.StatusNotFound},
		{"something not a picture", l.ada, "agents/ops/photo" + at(l.ada, "ops"), []byte("<svg onload=alert(1)>"), http.StatusBadRequest},
		{"a file over 4 MB", l.ada, "agents/ops/photo" + at(l.ada, "ops"), bytes.Repeat([]byte{0}, 4<<20+1), http.StatusRequestEntityTooLarge},
	} {
		if code, body := c.who.send("PUT", c.path, c.raw); code != c.code {
			t.Errorf("%s: %d %s, want %d", c.what, code, body, c.code)
		}
	}
	if got := consoleAgents(t, l.ada); got["ops"].Photo != "" || got["bob"].Photo != "" {
		t.Fatalf("after only refusals: %+v %+v, want no pictures", got["ops"].Photo, got["bob"].Photo)
	}

	if code, body := l.ada.send("PUT", "agents/ops/photo"+at(l.ada, "ops"), face); code != http.StatusOK {
		t.Fatalf("Ada putting up ops's picture: %d %s", code, body)
	}
	if code, body := l.bob.send("PUT", "agents/bob/photo"+at(l.bob, "bob"), picture(t, "jpeg", 300, 200, color.RGBA{B: 200, A: 255})); code != http.StatusOK {
		t.Fatalf("Bob putting up his own agent's picture: %d %s", code, body)
	}
	seen := consoleAgents(t, l.bob)
	if !strings.HasPrefix(seen["ops"].Photo, "/api/photos/agents/ops?org=lab&v=") || !strings.HasPrefix(seen["bob"].Photo, "/api/photos/agents/bob?org=lab&v=") {
		t.Fatalf("Bob sees %q and %q, want each agent's picture", seen["ops"].Photo, seen["bob"].Photo)
	}
	// Kept drawn again, at most 512 pixels a side, and shown to anyone in the org on the console's page.
	code, typ, body := fetch(t, l.bob, seen["ops"].Photo)
	if code != http.StatusOK || typ != "image/jpeg" {
		t.Fatalf("ops's picture: %d %s", code, typ)
	}
	if img, _, err := image.DecodeConfig(bytes.NewReader(body)); err != nil || img.Width != 512 || img.Height != 512 {
		t.Fatalf("ops's picture is %+v (%v), want it drawn again at 512 a side", img, err)
	}
	if code, _, _ := fetch(t, l.bob, strings.Replace(seen["ops"].Photo, "org=lab", "org=elsewhere", 1)); code != http.StatusForbidden {
		t.Fatalf("a picture asked for in an org Bob is not in: %d", code)
	}
	if n := len(fs.called("apps.icon.set")) - made; n != 0 {
		t.Fatalf("Slack was asked to change %d icons, want a picture kept here to send none by itself", n)
	}

	// Taken down, the address shows nothing.
	if code := l.bob.call("DELETE", "agents/ops/photo"+at(l.bob, "ops"), true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member taking the org's agent's picture down: %d", code)
	}
	if code := l.ada.call("DELETE", "agents/ops/photo"+at(l.ada, "ops"), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada taking ops's picture down: %d", code)
	}
	if code, _, _ := fetch(t, l.ada, seen["ops"].Photo); code != http.StatusNotFound || consoleAgents(t, l.ada)["ops"].Photo != "" {
		t.Fatalf("ops's picture after it was taken down: %d", code)
	}
}

// A persistent agent removed and made again under its name is another agent: it has none of the first
// one's picture, and a change the page meant for the first one does not reach it.
func TestAnAgentMadeAgainHasNoneOfTheFirstOnesPicture(t *testing.T) {
	l, _, _, _, desk := staffedLab(t)
	first := madeAt(t, l.bob, "bob")
	if code, body := l.bob.send("PUT", "agents/bob/photo?org=lab&at="+url.QueryEscape(first), picture(t, "png", 600, 600, color.White)); code != http.StatusOK {
		t.Fatalf("Bob's picture: %d %s", code, body)
	}
	was := consoleAgents(t, l.bob)["bob"].Photo
	if code := l.bob.call("DELETE", "agents/bob?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing bob: %d", code)
	}
	time.Sleep(2 * time.Millisecond) // made again at another moment, as any person could
	if err := desk.Post(context.Background(), "agents/create", persistent.Settings{Name: "bob", Personal: true, Key: "sk-ant-right"}, nil); err != nil {
		t.Fatal(err)
	}
	if again := madeAt(t, l.bob, "bob"); again == first {
		t.Fatalf("the agent made again was made at %s, as the first one", again)
	}
	if got := consoleAgents(t, l.bob)["bob"].Photo; got != "" {
		t.Fatalf("bob made again shows %q, want no picture", got)
	}
	if code, _, _ := fetch(t, l.bob, was); code != http.StatusNotFound {
		t.Fatalf("the first bob's picture is still served: %d", code)
	}
	// What a page still showing the first one sends is refused, and changes nothing of the second's.
	stale := "agents/bob/photo?org=lab&at=" + url.QueryEscape(first)
	if code, body := l.bob.send("PUT", stale, picture(t, "png", 600, 600, color.Black)); code != http.StatusConflict {
		t.Fatalf("a picture for the first bob: %d %s, want it refused", code, body)
	}
	if code, body := l.bob.send("PUT", "agents/bob/photo?org=lab&at="+url.QueryEscape(madeAt(t, l.bob, "bob")), picture(t, "png", 600, 600, color.White)); code != http.StatusOK {
		t.Fatalf("the second bob's own picture: %d %s", code, body)
	}
	if code := l.bob.call("DELETE", stale, true, nil, nil); code != http.StatusConflict {
		t.Fatalf("taking the first bob's picture down: %d, want it refused", code)
	}
	if consoleAgents(t, l.bob)["bob"].Photo == "" {
		t.Fatal("a removal meant for the first bob took the second's picture down")
	}
}

// An owner of the org gives an agent's picture to its own Slack bot, through the icon path the org's apps
// are changed by. Only the agent's own bot, as it is when Slack is asked, is changed: not another agent's,
// not the org's own app, and not one given to another agent since the page was drawn. A refusal from Slack
// says why, and asking again works once Slack takes it.
func TestAnOwnerGivesAnAgentsPictureToItsOwnSlackBot(t *testing.T) {
	l, _, fs, laptop, _ := staffedLab(t)
	orgApp := slackWithBots(t, l, "ops", "bob")
	made := len(fs.called("apps.icon.set"))
	at := func(b *browser, name string) string { return "?org=lab&at=" + url.QueryEscape(madeAt(t, b, name)) }
	botOf := func(name string) string { return consoleAgents(t, l.ada)[name].Sources[0].Apps[0].ID }
	opsBot, bobBot := botOf("ops"), botOf("bob")
	give := func(b *browser, agent, app string) (int, string) {
		t.Helper()
		return b.send("POST", "agents/"+agent+"/photo/slack/"+app+at(b, agent), nil)
	}

	if code, body := give(l.ada, "ops", opsBot); code != http.StatusNotFound || !strings.Contains(body, "no picture") {
		t.Fatalf("ops's bot before ops has a picture: %d %s", code, body)
	}
	if code, body := l.ada.send("PUT", "agents/ops/photo"+at(l.ada, "ops"), picture(t, "png", 300, 200, color.RGBA{G: 200, A: 255})); code != http.StatusOK {
		t.Fatalf("ops's picture: %d %s", code, body)
	}
	if code, body := l.bob.send("PUT", "agents/bob/photo"+at(l.bob, "bob"), picture(t, "png", 600, 600, color.White)); code != http.StatusOK {
		t.Fatalf("bob's picture: %d %s", code, body)
	}

	for _, c := range []struct {
		what       string
		who        *browser
		agent, app string
		code       int
	}{
		{"a member, his own agent's bot", l.bob, "bob", bobBot, http.StatusForbidden},
		{"another agent's bot", l.ada, "ops", bobBot, http.StatusNotFound},
		{"the org's own app", l.ada, "ops", orgApp, http.StatusNotFound},
		{"an app the org does not have", l.ada, "ops", "A9999999", http.StatusNotFound},
	} {
		if code, body := give(c.who, c.agent, c.app); code != c.code {
			t.Errorf("%s: %d %s, want %d", c.what, code, body, c.code)
		}
	}
	if code, body := l.ada.send("POST", "agents/ops/photo/slack/"+opsBot+"?org=lab&at=2001-01-01T00:00:00Z", nil); code != http.StatusConflict {
		t.Fatalf("a page drawn before ops was made again: %d %s", code, body)
	}
	if n := len(fs.called("apps.icon.set")) - made; n != 0 {
		t.Fatalf("Slack was asked %d times, want nothing refused here to reach it", n)
	}

	// Slack is busy, then takes it when asked again: the picture, drawn on a square Slack takes.
	fs.mu.Lock()
	fs.iconError = "ratelimited"
	fs.mu.Unlock()
	if code, body := give(l.ada, "ops", opsBot); code != http.StatusServiceUnavailable || !strings.Contains(body, "try again") {
		t.Fatalf("Slack busy: %d %s, want it said to try again", code, body)
	}
	fs.mu.Lock()
	fs.iconError = ""
	fs.mu.Unlock()
	if code, body := give(l.ada, "ops", opsBot); code != http.StatusOK {
		t.Fatalf("asking again: %d %s", code, body)
	}
	calls := fs.called("apps.icon.set")[made:]
	if len(calls) != 2 {
		t.Fatalf("Slack was asked %d times, want twice", len(calls))
	}
	f, _ := calls[1]["file"].(fakeFile)
	img, format, err := image.DecodeConfig(bytes.NewReader(f.Data))
	if calls[1]["app_id"] != opsBot || err != nil || format != "png" || img.Width != 512 || img.Height != 512 || f.Type != "image/png" {
		t.Fatalf("Slack was sent %v, a %s %dx%d (%v), want ops's bot given a 512 square PNG", calls[1]["app_id"], format, img.Width, img.Height, err)
	}

	// ops's bot given to Bob's agent since: a page still showing it as ops's changes nothing.
	if err := laptop.Post(context.Background(), "slack/bots", slack.BotsRequest{Op: "restart", Name: "ops", Persistent: "bob"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := give(l.ada, "ops", opsBot); code != http.StatusNotFound {
		t.Fatalf("a bot given to another agent: %d %s, want it refused", code, body)
	}
	if n := len(fs.called("apps.icon.set")) - made; n != 2 {
		t.Fatalf("Slack was asked %d times, want the bot now Bob's agent's left alone", n)
	}
}

// slackWithBots sets Slack up for the lab with an app of its own, and gives each agent named an installed
// bot. It returns the org's own app.
func slackWithBots(t *testing.T, l lab, agents ...string) string {
	t.Helper()
	if code := l.ada.call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	for _, name := range agents {
		who := l.ada
		if name == "bob" {
			who = l.bob
		}
		if code := who.call("POST", "agents/"+name+"/apps/slack?org=lab", true, nil, nil); code != http.StatusOK {
			t.Fatalf("making %s a bot: %d", name, code)
		}
		u, _ := url.Parse(consoleAgents(t, l.ada)[name].Sources[0].Apps[0].InstallURL)
		if code, page := get(t, l.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
			t.Fatalf("installing %s's bot: %d %s", name, code, page)
		}
	}
	for _, i := range l.state(l.ada).Integrations {
		if i.Name == slack.Name {
			return i.IconApp
		}
	}
	t.Fatal("the org has no app of its own")
	return ""
}

// madeAt is when the console says a persistent agent was made, as its page sends it back.
func madeAt(t *testing.T, b *browser, name string) string {
	t.Helper()
	a, ok := consoleAgents(t, b)[name]
	if !ok || a.At.IsZero() {
		t.Fatalf("%s: %+v, want an agent with the time it was made", name, a)
	}
	return a.At.UTC().Format(time.RFC3339Nano)
}

// fetch is what the console's page gets for a picture at path, from b.
func fetch(t *testing.T, b *browser, path string) (int, string, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", b.base+path, nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), out.Bytes()
}
