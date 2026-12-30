package orgserver

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/agentapi"
)

func TestOwnersSayHowAgentsWriteToPeople(t *testing.T) {
	l := newLab(t)
	set := func(b *browser, text any) int {
		return b.call("PUT", "org/style?org=lab", true, map[string]any{"text": text}, nil)
	}
	if st := l.state(l.bob); st.Style != "" || st.StyleDefault != agentapi.DefaultStyle {
		t.Fatalf("an org that hasn't said: style %q, default %q", st.Style, st.StyleDefault)
	}
	if code := set(l.bob, "Shout."); code != http.StatusForbidden {
		t.Errorf("a member setting the style: %d", code)
	}
	for what, text := range map[string]any{
		"too long":     strings.Repeat("é", agentapi.StyleMax+1),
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

func TestMachineSetsStyleAndExtensionsReadItThroughHost(t *testing.T) {
	ext := newFakeExt("chat", "TeamChat")
	o := newOrg(t, ext)
	c := o.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	var got agentapi.StyleResult
	if err := c.Post(ctx, "style", agentapi.StyleRequest{}, &got); err != nil || got.Text != "" {
		t.Fatalf("an org that hasn't said: %q, %v", got.Text, err)
	}
	long := strings.Repeat("x", agentapi.StyleMax+1)
	if err := c.Post(ctx, "style", agentapi.StyleRequest{Text: &long}, nil); err == nil {
		t.Fatal("a machine set a style that is too long")
	}
	style := "Two sentences. No headers."
	if err := c.Post(ctx, "style", agentapi.StyleRequest{Text: &style}, &got); err != nil || got.Text != style {
		t.Fatalf("a machine setting the style: %q, %v", got.Text, err)
	}
	if hGot := ext.host.Style("acme"); hGot != style {
		t.Fatalf("Host.Style = %q, want %q", hGot, style)
	}
}
