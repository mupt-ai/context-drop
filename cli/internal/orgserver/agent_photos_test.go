package orgserver

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/persistent"
)

// A persistent agent has a picture of its own, which whoever changes the agent puts up and takes down in
// the console, and everyone in the org sees beside it.
func TestAPersistentAgentsPictureIsPutUpByWhoeverChangesIt(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	at := func(b *browser, name string) string { return "?org=lab&at=" + url.QueryEscape(madeAt(t, b, name)) }
	face := picture(t, "png", 900, 900, color.RGBA{R: 200, G: 80, B: 40, A: 255})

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
	time.Sleep(2 * time.Millisecond)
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

func madeAt(t *testing.T, b *browser, name string) string {
	t.Helper()
	a, ok := consoleAgents(t, b)[name]
	if !ok || a.At.IsZero() {
		t.Fatalf("%s: %+v, want an agent with the time it was made", name, a)
	}
	return a.At.UTC().Format(time.RFC3339Nano)
}

func fetch(t *testing.T, b *browser, path string) (int, string, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", b.base+path, nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), body
}
