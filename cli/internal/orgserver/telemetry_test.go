package orgserver

import (
	"bytes"
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/telemetry"
	"contextdrop.dev/context-drop/internal/telemetry/telemetrytest"
)

// A hosted server with PostHog and Sentry: an org is made, a machine joins and opens the console, the
// console sends its screens and an error, and a person makes an org and looks around. PostHog learns
// which of those happened, by hashed IDs alone, and Sentry the error without the server's words;
// neither learns a name, and nobody signed out is heard.
func TestAHostedServerSendsOnlyAllowedEvents(t *testing.T) {
	col := telemetrytest.New(t)
	tel, err := telemetry.New(telemetry.Config{PostHogKey: "phc_test", PostHogHost: col.PostHogHost, SentryDSN: col.SentryDSN, Salt: "salt"})
	if err != nil {
		t.Fatal(err)
	}
	o := startOrg(t, testStore(t), "northwind", func(s *Server) { s.Telemetry = tel })
	ctx := context.Background()
	m, err := pool.Join(ctx, nil, o.srv.URL, o.token, "alice-laptop")
	if err != nil {
		t.Fatal(err)
	}
	link, err := (pool.Client{Membership: m}).WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t, o.srv.URL)
	if code := b.call("POST", "session", true, map[string]string{"token": strings.TrimPrefix(link, o.srv.URL+"/#login=")}, nil); code != http.StatusOK {
		t.Fatalf("sign-in: %d", code)
	}
	var me webMe
	if b.call("GET", "me", true, nil, &me); me.Telemetry == nil || !me.Telemetry.Views || !me.Telemetry.Errors {
		t.Fatalf("the console was not told to send: %+v", me.Telemetry)
	}
	for _, in := range []map[string]any{
		{"view": "machines"},
		{"view": "machines/alice-laptop"}, // not a screen the console has
		{"error": map[string]any{"type": "Error", "message": "no machine alice-laptop in northwind",
			"frames": []map[string]any{{"function": "refresh", "file": "app.js", "line": 2900, "col": 5}}}},
	} {
		if code := b.call("POST", "telemetry", true, in, nil); code != http.StatusNoContent {
			t.Fatalf("telemetry %v: %d", in, code)
		}
	}
	// A browser that asks not to be tracked is not, and nor is anyone not signed in.
	req, _ := http.NewRequest("POST", o.srv.URL+"/api/telemetry", bytes.NewReader([]byte(`{"view":"people"}`)))
	req.Header.Set("X-Context-Drop", "web")
	req.Header.Set("Sec-GPC", "1")
	if resp, err := b.c.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("telemetry with Sec-GPC: %v %v", resp, err)
	}
	anon := newBrowser(t, o.srv.URL)
	anon.call("POST", "telemetry", true, map[string]any{"view": "activity"}, nil)
	anon.call("POST", "telemetry", true, map[string]any{"error": map[string]any{"type": "TypeError", "message": "x is not a function"}}, nil)

	o.stop()

	// Where people sign in, a person's view is counted in the org on screen, when they are in it.
	p := logintest.New()
	t.Cleanup(p.Close)
	people := startOrg(t, testStore(t), "contoso", func(s *Server) {
		s.Telemetry = tel
		s.Logins = []*Login{GitHubLogin(p.ClientID, p.ClientSecret, p.URL, p.URL+"/api")}
	})
	ada, _ := signInAs(t, people, p, ada)
	if code := ada.call("POST", "orgs", true, map[string]string{"name": "fabrikam"}, nil); code != http.StatusCreated {
		t.Fatalf("create org: %d", code)
	}
	ada.call("POST", "telemetry", true, map[string]any{"view": "people", "org": "fabrikam"}, nil)
	ada.call("POST", "telemetry", true, map[string]any{"view": "agents", "org": "contoso"}, nil) // not hers
	people.stop()
	tel.Close(ctx)

	for _, name := range []string{"northwind", "contoso", "fabrikam", "alice", "Ada", "1001"} {
		if raw := col.Raw(); strings.Contains(raw, name) {
			t.Fatalf("%q left the server:\n%s", name, raw)
		}
	}
	orgs := map[any]string{}
	for _, name := range []string{"northwind", "contoso", "fabrikam"} {
		orgs[tel.Pseudonym("org", name)] = name
	}
	var got []string
	for _, e := range col.Events() {
		props := e["properties"].(map[string]any)
		line := e["event"].(string)
		for _, k := range []string{"via", "provider", "view"} {
			if v, ok := props[k]; ok {
				line += " " + k + "=" + v.(string)
			}
		}
		if org, ok := props["org"]; ok {
			line += " in " + orgs[org]
		}
		got = append(got, line)
	}
	want := []string{"org_created via=admin in northwind", "machine_joined via=join token in northwind", "console_signed_in provider=machine in northwind",
		"console_viewed view=machines in northwind", "org_created via=admin in contoso", "org_created via=console in fabrikam",
		"console_viewed view=people in fabrikam", "console_viewed view=agents"}
	if !slices.Equal(got, want) {
		t.Fatalf("PostHog got %q, want %q", got, want)
	}
	if last := col.Events()[3]; last["distinct_id"] != tel.Pseudonym("machine", "northwind/alice-laptop") {
		t.Errorf("a view is not the machine's: %v", last)
	}
	errs, _ := col.Errors()
	if len(errs) != 1 {
		t.Fatalf("Sentry got %d errors, want 1", len(errs))
	}
	if ex := errs[0]["exception"].(map[string]any)["values"].([]any)[0].(map[string]any); ex["type"] != "Error" || ex["value"] != "" {
		t.Errorf("the console's error = %v", ex)
	}
}

// A server without telemetry, as every self-hosted one starts, tells the console to send nothing,
// and takes what an older page sends without complaint.
func TestTheConsoleSendsNothingWithoutTelemetry(t *testing.T) {
	o := newOrg(t)
	var me map[string]any
	b := newBrowser(t, o.srv.URL)
	if b.call("GET", "me", true, nil, &me); me == nil || me["telemetry"] != nil {
		t.Fatalf("me = %v", me)
	}
	if code := b.call("POST", "telemetry", true, map[string]any{"view": "agents"}, nil); code != http.StatusNoContent {
		t.Fatalf("telemetry: %d", code)
	}
}

// Every page the console has is a view the server counts; a new page left out would go uncounted.
func TestEveryConsolePageIsACountedView(t *testing.T) {
	js, err := webFiles.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	pages := regexp.MustCompile(`const PAGES = \{([^}]*)\}`).FindSubmatch(js)
	if pages == nil {
		t.Fatal("app.js has no PAGES")
	}
	for _, m := range regexp.MustCompile(`"?([a-z-]+)"?: "`).FindAllSubmatch(pages[1], -1) {
		if !slices.Contains(consoleViews, string(m[1])) {
			t.Errorf("console page %q is not in consoleViews", m[1])
		}
	}
}
