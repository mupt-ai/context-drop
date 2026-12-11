package orgserver

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestOwnersSayHowAgentsWriteToPeople(t *testing.T) {
	l := newLab(t)
	set := func(b *browser, text any) int {
		return b.call("PUT", "org/style?org=lab", true, map[string]any{"text": text}, nil)
	}
	if st := l.state(l.bob); st.Style != "" || st.StyleDefault != pool.DefaultStyle {
		t.Fatalf("an org that hasn't said: style %q, default %q", st.Style, st.StyleDefault)
	}
	if code := set(l.bob, "Shout."); code != http.StatusForbidden {
		t.Errorf("a member setting the style: %d", code)
	}
	for what, text := range map[string]any{
		"too long":     strings.Repeat("é", pool.StyleMax+1),
		"a null":       "Short\x00",
		"not a string": 7,
		"no text":      nil,
	} {
		if code := set(l.ada, text); code != http.StatusBadRequest {
			t.Errorf("a style with %s: %d", what, code)
		}
	}
	if st := l.state(l.bob); st.Style != "" {
		t.Fatalf("a refused change set the style to %q", st.Style)
	}

	if code := set(l.ada, "  Two sentences.\r\nNo headers.  "); code != http.StatusOK {
		t.Fatalf("Ada setting the style: %d", code)
	}
	if st := l.state(l.bob); st.Style != "Two sentences.\nNo headers." {
		t.Fatalf("the style for Bob: %q", st.Style)
	}
	// It is kept: another server on the same database has it.
	if got := newOrgOn(t, l.server.store).server.store.Style("lab"); got != "Two sentences.\nNo headers." {
		t.Fatalf("the style from the database: %q", got)
	}
	// An empty one goes back to the default.
	if code := set(l.ada, " "); code != http.StatusOK {
		t.Fatalf("resetting the style: %d", code)
	}
	if st := l.state(l.bob); st.Style != "" {
		t.Fatalf("the style after a reset: %q", st.Style)
	}
	if got := logged(t, l.ada, "lab", evOrgStyle); len(got) != 2 || got[0] != "org.style | Ada Lovelace |  | " || got[1] != "org.style | Ada Lovelace |  | reset" {
		t.Fatalf("log: %q", got)
	}

	// A deleted org takes its style.
	set(l.ada, "Two sentences.")
	if code := l.ada.call("DELETE", "org?org=lab", true, map[string]string{"name": "lab"}, nil); code != http.StatusNoContent {
		t.Fatalf("deleting lab: %d", code)
	}
	if got := l.server.store.Style("lab"); got != "" {
		t.Fatalf("the deleted org's style was kept: %q", got)
	}
}

// A machine sets the style as `cdrop style` does, and an agent a person writes to is told it under
// their message, where it is about to write back.
func TestAPersonsMessageCarriesTheOrgsStyle(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	ctx := context.Background()
	var got pool.StyleResult
	if err := c.Post(ctx, "style", pool.StyleRequest{}, &got); err != nil || got.Text != "" {
		t.Fatalf("an org that hasn't said: %q, %v", got.Text, err)
	}
	long := strings.Repeat("x", pool.StyleMax+1)
	if err := c.Post(ctx, "style", pool.StyleRequest{Text: &long}, nil); err == nil {
		t.Fatal("a machine set a style that is too long")
	}
	out, err := c.Send(ctx, pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:C0000DEP/")
	reply := func(id, text, at string) pool.LocalSend {
		t.Helper()
		before := laptop.sentCount()
		o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": at, "thread_ts": ts})
		waitFor(t, "the reply to reach the agent", func() bool { return laptop.sentCount() == before+1 })
		laptop.mu.Lock()
		defer laptop.mu.Unlock()
		return laptop.sent[before]
	}
	if got := reply("E1", "yes", "1700000011.000000"); strings.Contains(got.Text, "how to write") || !strings.HasSuffix(got.Text, `"..."`) {
		t.Fatalf("a message in an org that hasn't said: %q", got.Text)
	}

	style := "Two sentences. No headers."
	if err := c.Post(ctx, "style", pool.StyleRequest{Text: &style}, &got); err != nil || got.Text != style {
		t.Fatalf("a machine setting the style: %q, %v", got.Text, err)
	}
	if got := reply("E2", "wait", "1700000012.000000"); !strings.Contains(got.Text, "wait") || !strings.HasSuffix(got.Text, pool.StyleNote(style)) {
		t.Fatalf("a message in an org with a style: %q", got.Text)
	}
}

// A persistent agent has instructions of its own for how to write, so a person's message reaches it as
// they said it, through the org's app or its own bot, and an agent on a machine is still told the org's style
// under it.
func TestAPersistentAgentIsNotToldTheOrgsStyle(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	style := "Two sentences. No headers."
	if err := o.c.Post(ctx, "style", pool.StyleRequest{Text: &style}, nil); err != nil {
		t.Fatal(err)
	}
	own := o.ownBot(t, "ops")
	deployer := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0]
	u, _ := url.Parse(deployer.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	answered := func(text string) {
		t.Helper()
		waitFor(t, "the answer to "+text, func() bool {
			return slices.ContainsFunc(o.posts(), func(p map[string]any) bool { return p["text"] == "you said: "+text })
		})
	}

	o.dm(t, "E1", "through the app", "1700000080.000000")
	answered("through the app")
	o.botEvent(t, own, "own-signing", "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "through its bot", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000081.000000"})
	answered("through its bot")
	res, err := o.c.Read(ctx, ops, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		if strings.Contains(e.Text, pool.StyleNote(style)) {
			t.Fatalf("the persistent agent was told the org's style: %q", e.Text)
		}
	}

	o.botEvent(t, deployer.AppID, "own-signing", "E3", map[string]any{"type": "message", "user": "U0000ALX", "text": "to the deployer", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000082.000000"})
	waitFor(t, "the DM to the agent's bot", func() bool { return o.laptop.sentCount() == 1 })
	o.laptop.mu.Lock()
	defer o.laptop.mu.Unlock()
	if got := o.laptop.sent[0].Text; !strings.Contains(got, "to the deployer") || !strings.HasSuffix(got, pool.StyleNote(style)) {
		t.Fatalf("the agent on the laptop got %q, want the org's style under it", got)
	}
}
