package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions"
)

// The server fetches a bot's picture from where Slack says it is, so it asks nowhere else: only Slack's
// own hosts and the Web API's, with no redirect followed, and only a picture comes back.
func TestABotsPictureIsFetchedOnlyFromSlack(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("png"))
	}))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pic.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("png"))
		case "/away.png":
			http.Redirect(w, r, other.URL+"/pic.png", http.StatusFound)
		case "/page.html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<script>"))
		case "/huge.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(make([]byte, pictureMax+1))
		}
	}))
	defer api.Close()
	e := &Ext{API: api.URL}
	ctx := context.Background()
	if got := e.pictureData(ctx, api.URL+"/pic.png"); got != "data:image/png;base64,cG5n" {
		t.Fatalf("a picture on the Web API's host: %q", got)
	}
	for _, addr := range []string{other.URL + "/pic.png", api.URL + "/away.png", api.URL + "/page.html", api.URL + "/huge.png", "file:///etc/passwd"} {
		if got := e.pictureData(ctx, addr); got != "" {
			t.Errorf("%s: %q, want no picture", addr, got)
		}
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("another host was asked %d times", n)
	}
}

// identityHost unseals a token as itself; botIcon asks nothing else.
type identityHost struct{ extensions.Host }

func (identityHost) Seal(s string) (string, error)   { return s, nil }
func (identityHost) Unseal(s string) (string, error) { return s, nil }

// A new icon given while Slack is being asked for a bot's picture makes the answer old: it is shown that
// once, and not kept, so the next load asks Slack again and gets the new one.
func TestABotsPictureAskedForAsItsIconChangesIsNotKept(t *testing.T) {
	var e *Ext
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users.info":
			// The owner gives the bot a new icon while Slack answers with the old one.
			e.iconMu.Lock()
			e.iconsSet = map[string]int{"acme|A1": 1}
			e.iconMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "user": map[string]any{"profile": map[string]any{"image_72": "http://" + r.Host + "/old.png"}}})
		case "/old.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("old"))
		}
	}))
	defer api.Close()
	e = &Ext{API: api.URL, host: identityHost{}}
	b := Bot{AppID: "A1", TokenSealed: "xoxb-own", BotUserID: "U0000BOT"}
	if got := e.botIcon(context.Background(), "acme", b); got != "data:image/png;base64,b2xk" {
		t.Fatalf("the picture Slack gave: %q", got)
	}
	if kept, ok := e.icons["acme|A1"]; ok {
		t.Fatalf("kept %+v, want the old picture dropped once a new icon was given", kept)
	}
}
