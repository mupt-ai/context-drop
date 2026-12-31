package orgserver

import (
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// On a server open to the internet only through Funnel, registered extension public webhook routes
// and signed machine photos are reachable, and nothing else of the server is there.
func TestTheInternetReachesOnlyTheWebhooks(t *testing.T) {
	chat := newFakeExt("chat", "TeamChat")
	o := newOrg(t, chat)
	o.join(&fakeMachine{name: "laptop"})
	public := httptest.NewServer(o.server.PublicHandler())
	t.Cleanup(public.Close)

	req, _ := http.NewRequest("POST", public.URL+"/v1/chat/events", strings.NewReader(`{"event":"ping"}`))
	if got := respond(t, req); got != "200 public-ok" {
		t.Errorf("extension public webhook: %q", got)
	}

	p, err := cleanPhoto(picture(t, "png", 8, 8, color.White))
	if err != nil {
		t.Fatal(err)
	}
	if err := o.server.store.SetMachinePhoto("acme", "laptop", p); err != nil {
		t.Fatal(err)
	}
	o.server.PublicURL = "https://ctx.example.com"
	photo, _ := http.NewRequest("GET", public.URL+strings.TrimPrefix(o.server.publicMachinePhoto("acme", "laptop"), o.server.PublicURL), nil)
	if got := respond(t, photo); !strings.HasPrefix(got, "200 ") {
		t.Errorf("public fetch of a machine's photo: %.40q", got)
	}

	// Routes the server has, which only people and machines on its network call.
	private := o.srv.Config.Handler.(*http.ServeMux)
	for _, route := range []string{
		"GET /", "GET /console/app.js", "GET /install.sh", "GET /api/me", "GET /api/state", "POST /api/session", "GET /api/photos/machines/laptop",
		"POST /v1/join", "POST /v1/orgs", "POST /v1/acme/list", "POST /v1/acme/send", "GET /v1/acme/connect",
		"GET /v1/chat/oauth", "POST /v1/acme/chat/setup",
	} {
		method, path, _ := strings.Cut(route, " ")
		if _, pattern := private.Handler(httptest.NewRequest(method, path, nil)); pattern == "" {
			t.Errorf("%s is no route of the server, so its absence proves nothing", route)
		}
		req, _ := http.NewRequest(method, public.URL+path, nil)
		if got := respond(t, req); !strings.HasPrefix(got, "404 ") {
			t.Errorf("the internet reached %s: %.60q", route, got)
		}
	}
}

// respond makes a request and returns its status code and body, as "200 body".
func respond(t *testing.T, req *http.Request) string {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.Status[:3] + " " + string(b)
}
