package orgserver

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions/slack"
)

// An app setup makes is named Drop unless the org names it, and starts with the Dari mark for its
// picture, sent to Slack's apps.icon.set with the configuration token. An app the org keeps or brings, and
// an agent's bot, keep the picture they have: setup gives none of them one.
func TestSetupGivesTheAppItMakesTheDariMark(t *testing.T) {
	mark, err := os.ReadFile("../extensions/slack/dari.png")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ asked, named string }{{"", slack.DefaultAppName}, {"Lab Agents", "Lab Agents"}} {
		_, fs, _, c2 := slackOrg(t)
		ctx := context.Background()
		var made slack.SetupResult
		if err := c2.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: c.asked}, &made); err != nil {
			t.Fatal(err)
		}
		if m, _ := fs.called("apps.manifest.create")[0]["manifest"].(string); made.Name != c.named || !strings.Contains(m, `"name":"`+c.named+`"`) {
			t.Fatalf("named %q: made %q from %s, want %q", c.asked, made.Name, m, c.named)
		}
		calls, auths := fs.called("apps.icon.set"), fs.auths("apps.icon.set")
		if len(calls) != 1 || !made.Icon {
			t.Fatalf("named %q: Slack was asked for %d icons, setup says icon %v; want the made app given one", c.asked, len(calls), made.Icon)
		}
		f, _ := calls[0]["file"].(fakeFile)
		if calls[0]["app_id"] != made.AppID || f.Type != "image/png" || !bytes.Equal(f.Data, mark) || auths[0] != "Bearer xoxe.xoxp-rotated" {
			t.Fatalf("named %q: Slack was asked %v with %s, want %s given the Dari mark with the configuration token", c.asked, calls[0], auths[0], made.AppID)
		}

		// Setup again keeps the app, and whatever picture it has now.
		var again slack.SetupResult
		if err := c2.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-2"}, &again); err != nil || !again.Kept || again.Icon {
			t.Fatalf("setup again: %+v %v, want the app kept as it is", again, err)
		}
		// An agent's bot is made with no picture from setup's.
		if err := c2.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: "deployer"}, nil); err != nil {
			t.Fatal(err)
		}
		if n := len(fs.called("apps.icon.set")); n != 1 {
			t.Fatalf("named %q: Slack was asked for %d icons after setup again and a bot, want none past the first", c.asked, n)
		}
	}

	_, fs, _, c := slackOrg(t)
	var brought slack.SetupResult
	req := slack.SetupRequest{Refresh: "xoxe-refresh-1", App: "A0BROUGHT", ClientID: "their-cid", ClientSecret: "their-csecret", SigningSecret: "their-signing"}
	if err := c.Post(context.Background(), "slack/setup", req, &brought); err != nil {
		t.Fatal(err)
	}
	if n := len(fs.called("apps.icon.set")); n != 0 || brought.Icon || brought.Name != "Their App" {
		t.Fatalf("a brought app: %+v, Slack asked for %d icons; want its own name and picture kept", brought, n)
	}
}

// Slack may not take an icon from the server's token. The app is made and installs all the same, and
// setup says it has no picture, so the person is sent to give it one.
func TestAnAppSlackRefusesTheDariMarkForIsStillMade(t *testing.T) {
	_, fs, _, c := slackOrg(t)
	fs.mu.Lock()
	fs.iconError = "not_allowed_token_type"
	fs.mu.Unlock()
	var made slack.SetupResult
	if err := c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, &made); err != nil {
		t.Fatalf("setup with the icon refused: %v, want the app made", err)
	}
	if made.AppID == "" || made.InstallURL == "" || made.Icon || made.Name != slack.DefaultAppName {
		t.Fatalf("setup with the icon refused: %+v, want the app named, ready to install, and said to have no picture", made)
	}
	if n := len(fs.called("apps.icon.set")); n != 1 {
		t.Fatalf("Slack was asked for %d icons, want one try", n)
	}
	var st slack.Status
	if err := c.Post(context.Background(), "slack/status", struct{}{}, &st); err != nil || st.AppID != made.AppID {
		t.Fatalf("status %+v %v, want the org on the app setup made", st, err)
	}
}
