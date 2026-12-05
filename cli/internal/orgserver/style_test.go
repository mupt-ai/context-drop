package orgserver

import (
	"context"
	"net/http"
	"strings"
	"testing"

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
		o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000AVY", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": at, "thread_ts": ts})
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
