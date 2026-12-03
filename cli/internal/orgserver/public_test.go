package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions/linear"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/pool"
)

// On a server open to the internet only through Funnel, Slack's and Linear's servers reach the routes
// they call, and nothing else of the server is there.
func TestTheInternetReachesOnlyTheWebhooks(t *testing.T) {
	fl, fs := &fakeLinear{}, &fakeSlack{}
	linearAPI, slackAPI := httptest.NewServer(fl), httptest.NewServer(fs)
	t.Cleanup(linearAPI.Close)
	t.Cleanup(slackAPI.Close)
	o := newOrg(t, &slack.Ext{SigningSecret: "signing", API: slackAPI.URL}, &linear.Ext{API: linearAPI.URL})
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.server.agents("acme")) == 1 })
	if err := c.Post(context.Background(), "linear/install", map[string]string{"key": "lin_api_x"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}

	public := httptest.NewServer(o.server.PublicHandler())
	t.Cleanup(public.Close)
	internet := &org{t: t, server: o.server, srv: public}

	// A reply on the issue reaches the agent, through the handlers Register already set up.
	if code := internet.comment(t, fl.secret, "c-9", "us-east-1, please"); code != http.StatusOK {
		t.Fatalf("Linear's webhook: status %d", code)
	}
	waitFor(t, "the reply to reach the agent", func() bool { return laptop.sentCount() == 1 })

	// Slack checks the events URL before it sends any, and fetches the pictures agents post under.
	body, _ := json.Marshal(map[string]string{"type": "url_verification", "challenge": "c-123"})
	req, _ := http.NewRequest("POST", public.URL+"/v1/slack/events", bytes.NewReader(body))
	for k, v := range slack.Sign("signing", body, time.Now()) {
		req.Header[k] = v
	}
	if got := respond(t, req); got != "200 c-123" {
		t.Errorf("Slack's URL check: %q", got)
	}
	icon, _ := http.NewRequest("GET", public.URL+"/v1/slack/icons/claude.png", nil)
	if got := respond(t, icon); !strings.HasPrefix(got, "200 ") {
		t.Errorf("Slack's icon fetch: %.40q", got)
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
		t.Errorf("Slack's fetch of a machine's photo: %.40q", got)
	}

	// Routes the server has, which only people and machines on its network call.
	private := o.srv.Config.Handler.(*http.ServeMux)
	for _, route := range []string{
		"GET /", "GET /app.js", "GET /install.sh", "GET /api/me", "GET /api/state", "POST /api/session", "GET /api/photos/machines/laptop",
		"POST /v1/join", "POST /v1/orgs", "POST /v1/acme/list", "POST /v1/acme/send", "GET /v1/acme/connect",
		"GET /v1/slack/oauth", "GET /v1/slack/link", "POST /v1/acme/slack/setup", "GET /v1/linear/oauth", "POST /v1/acme/linear/install",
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
