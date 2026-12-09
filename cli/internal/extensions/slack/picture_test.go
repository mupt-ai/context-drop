package slack

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
