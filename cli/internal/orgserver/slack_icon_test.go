package orgserver

import (
	"bytes"
	"encoding/base64"
	"image/color"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/slack"
)

// An owner gives the org's own Slack app, and an agent's bot, a new icon from the console: the picture goes
// to Slack's apps.icon.set as a file, with the org's configuration token. Nobody else, no app but the org's
// own, and no picture Slack would not take gets as far as Slack; and when Slack will not take an icon from
// the server, the console is told so, to send the owner to the app's page in Slack.
func TestAnOwnerChangesTheIconOfTheOrgsSlackAppAndItsBots(t *testing.T) {
	l, _, fs, _, _ := staffedLab(t)
	upload := func(b *browser, app string, raw []byte) (int, string) {
		t.Helper()
		return b.send("PUT", "connections/slack/apps/"+app+"/icon?org=lab", raw)
	}
	icon := picture(t, "png", 600, 600, color.RGBA{R: 40, G: 160, B: 120, A: 255})

	// The org has no app of its own yet, so nothing is its to change.
	if code, body := upload(l.ada, "A0000001", icon); code != http.StatusNotFound {
		t.Fatalf("an icon before the org has its own app: %d %s, want not found", code, body)
	}
	if code := l.ada.call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	if code := l.ada.call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("making ops a bot: %d", code)
	}
	// Setup gave the app it made the Dari mark; what follows is the owner's own.
	made := len(fs.called("apps.icon.set"))
	var orgApp string
	for _, i := range l.state(l.ada).Integrations {
		if i.Name == slack.Name {
			orgApp = i.IconApp
		}
	}
	bot := consoleAgents(t, l.ada)["ops"].Sources[0].Apps[0]
	if orgApp == "" || bot.ID == "" || bot.ID == orgApp || bot.SettingsURL != "https://api.slack.com/apps/"+bot.ID+"/general" {
		t.Fatalf("the org's app %q and ops's bot %+v, want each with its own ID and page", orgApp, bot)
	}

	for _, app := range []string{orgApp, bot.ID} {
		if code, body := upload(l.ada, app, icon); code != http.StatusNoContent {
			t.Fatalf("Ada changing %s's icon: %d %s", app, code, body)
		}
	}
	calls, auths := fs.called("apps.icon.set")[made:], fs.auths("apps.icon.set")[made:]
	if len(calls) != 2 {
		t.Fatalf("Slack was asked %d times, want once for each app", len(calls))
	}
	for i, app := range []string{orgApp, bot.ID} {
		f, _ := calls[i]["file"].(fakeFile)
		if _, link := calls[i]["url"]; link || calls[i]["app_id"] != app || !bytes.Equal(f.Data, icon) || f.Type != "image/png" || auths[i] != "Bearer xoxe.xoxp-rotated" {
			t.Fatalf("Slack was asked %v with %s, want %s's icon uploaded as a PNG with the configuration token", calls[i], auths[i], app)
		}
	}

	for _, c := range []struct {
		what string
		who  *browser
		app  string
		raw  []byte
		code int
	}{
		{"a member", l.bob, orgApp, icon, http.StatusForbidden},
		{"another org's app", l.ada, "A9999999", icon, http.StatusNotFound},
		{"a picture too small", l.ada, orgApp, picture(t, "png", 256, 256, color.White), http.StatusBadRequest},
		{"a picture too large", l.ada, bot.ID, picture(t, "png", 2048, 600, color.White), http.StatusBadRequest},
		{"a GIF", l.ada, orgApp, picture(t, "gif", 600, 600, color.White), http.StatusBadRequest},
		{"something not a picture", l.ada, orgApp, []byte("<svg onload=alert(1)>"), http.StatusBadRequest},
		{"a file over 4 MB", l.ada, orgApp, bytes.Repeat([]byte{0}, 4<<20+1), http.StatusRequestEntityTooLarge},
	} {
		if code, body := upload(c.who, c.app, c.raw); code != c.code {
			t.Errorf("%s: %d %s, want %d", c.what, code, body, c.code)
		}
	}
	if n := len(fs.called("apps.icon.set")) - made; n != 2 {
		t.Fatalf("Slack was asked %d times, want nothing refused here to reach it", n)
	}

	// Slack does not take an icon from the server's token: the console says so, to change it in Slack.
	fs.mu.Lock()
	fs.iconError = "not_allowed_token_type"
	fs.mu.Unlock()
	if code, body := upload(l.ada, bot.ID, icon); code != http.StatusConflict || !strings.Contains(body, `"code":"refused"`) || !strings.Contains(body, "not_allowed_token_type") {
		t.Fatalf("an icon Slack refuses the token for: %d %s, want it refused, saying why", code, body)
	}
	// What Slack says is wrong with a picture is the owner's to fix.
	fs.mu.Lock()
	fs.iconError = "invalid_icon_size"
	fs.mu.Unlock()
	if code, body := upload(l.ada, bot.ID, icon); code != http.StatusBadRequest || !strings.Contains(body, "512 to 2000 pixels") {
		t.Fatalf("an icon Slack says is the wrong size: %d %s", code, body)
	}
}

// An agent's installed bot shows on its Messaging tab with the picture people see in Slack, as Slack says
// with the bot's own token, fetched by the server. Slack is asked again once the owner gives the bot a new icon, and not on every
// load in between; a bot not installed yet has none.
func TestAnAgentsBotShowsItsSlackPicture(t *testing.T) {
	l, _, fs, _, _ := staffedLab(t)
	if code := l.ada.call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	if code := l.ada.call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("making ops a bot: %d", code)
	}
	// The console is given the picture itself, which its pages may show: they load pictures from the
	// server alone.
	shown := func(name string) string {
		return "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("png "+name))
	}
	bot := func() extensions.App {
		t.Helper()
		return consoleAgents(t, l.ada)["ops"].Sources[0].Apps[0]
	}
	if b := bot(); b.Installed || b.Icon != "" {
		t.Fatalf("a bot not installed yet: %+v, want no picture", b)
	}
	u, _ := url.Parse(bot().InstallURL)
	if code, page := get(t, l.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	if b := bot(); !b.Installed || b.Icon != shown("bot-1_72.png") {
		t.Fatalf("the installed bot: %+v, want the picture Slack shows", b)
	}
	bot()
	asked := func() []string {
		var by []string
		for i, c := range fs.called("users.info") {
			if c["user"] == "U0000BOT" {
				by = append(by, fs.auths("users.info")[i])
			}
		}
		return by
	}
	if by := asked(); len(by) != 1 || by[0] != "Bearer xoxb-own" {
		t.Fatalf("Slack was asked for the bot's picture %v, want once, with the bot's own token", by)
	}
	if code, body := l.ada.send("PUT", "connections/slack/apps/"+bot().ID+"/icon?org=lab", picture(t, "png", 600, 600, color.White)); code != http.StatusNoContent {
		t.Fatalf("a new icon: %d %s", code, body)
	}
	if b := bot(); b.Icon != shown("bot-2_72.png") || len(asked()) != 2 {
		t.Fatalf("after a new icon: %+v, asked %d times, want the new picture, asked again", b, len(asked()))
	}
}
