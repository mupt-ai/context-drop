package orgserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/api/orgserver/logintest"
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

	// Whole words only: a person's ID at the sign-in provider is digits, which a timestamp may also hold.
	for _, name := range []string{"northwind", "contoso", "fabrikam", "alice", "Ada", `\b1001\b`} {
		if raw := col.Raw(); regexp.MustCompile(name).MatchString(raw) {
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
		"console_viewed view=machines in northwind", "org_created via=admin in contoso", "console_signed_up", "org_created via=console in fabrikam",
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
	js, err := webFiles.ReadFile("web/console/router.js")
	if err != nil {
		t.Fatal(err)
	}
	pages := regexp.MustCompile(`const PAGES = \{([^}]*)\}`).FindSubmatch(js)
	if pages == nil {
		t.Fatal("router.js has no PAGES")
	}
	for _, m := range regexp.MustCompile(`"?([a-z-]+)"?: "`).FindAllSubmatch(pages[1], -1) {
		if !slices.Contains(consoleViews, string(m[1])) {
			t.Errorf("console page %q is not in consoleViews", m[1])
		}
	}
}

// postExt is an extension built into the server with a tool that posts to people and one that reads.
type postExt struct{ *fakeExt }

func (e postExt) Manifest() extensionapi.Manifest {
	schema := json.RawMessage(`{"type":"object"}`)
	return extensionapi.Manifest{Name: e.name, Tools: []extensionapi.ToolSpec{
		{Name: "post_chat", Description: "post", InputSchema: schema, Sends: true},
		{Name: "read_chat", Description: "read", InputSchema: schema, Safe: true},
	}}
}

func (e postExt) CallTool(_ context.Context, _ extensionapi.Caller, tool string, _ json.RawMessage) (string, error) {
	if tool == "post_chat" || tool == "read_chat" {
		return "ok", nil
	}
	return "", pool.Errorf("not_found", "no tool %s", tool)
}

// Every way a message crosses an org is counted as one message_sent, by who sent it and to whom: an
// agent's to agents, an agent's to people, and a person's to an agent, which alone is the person's. One
// nobody can place is never a person's. A message that reached nobody, a copy of one already sent, the
// second hand-over of the same message, a question, and one from a browser that asked not to be tracked
// are not counted, and nothing of what was said or who said it leaves.
func TestMessagesSentAreCountedOnceByWhoSentThem(t *testing.T) {
	col := telemetrytest.New(t)
	tel, err := telemetry.New(telemetry.Config{PostHogKey: "phc_test", PostHogHost: col.PostHogHost, Salt: "salt"})
	if err != nil {
		t.Fatal(err)
	}
	chat := postExt{newFakeExt("chat", "Chat")}
	o := startOrg(t, testStore(t), "northwind", func(s *Server) {
		s.Telemetry = tel
		s.Extensions = []extensionapi.Extension{chat}
	})
	ctx := context.Background()
	laptop := o.join(&fakeMachine{name: "laptop", agents: []pool.Agent{
		agent("laptop", "cc-00000001", "/work/app", "main", "", ""), agent("laptop", "cc-00000002", "/work/app", "main", "", "")}})
	devbox := o.join(&fakeMachine{name: "devbox", agents: []pool.Agent{agent("devbox", "cx-00000003", "/work/api", "main", "", "")}})
	waitFor(t, "both machines to report", func() bool { l, _ := devbox.List(ctx, pool.Selector{}); return len(l) == 3 })
	if _, err := o.server.store.db.Exec(`INSERT INTO org_members (org, user_id, role, added_at) VALUES ('northwind', 'u_ada', ?, ?)`, roleMember, now()); err != nil {
		t.Fatal(err)
	}
	const secret = "the launch code is PINEAPPLE"
	send := func(c pool.Client, in pool.SendRequest) {
		t.Helper()
		in.Text = secret
		if _, err := c.Send(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	var want []string

	// An agent to one agent, and to every other agent in the org: one message each time.
	send(laptop, pool.SendRequest{Target: pool.Selector{ID: "devbox/cx-00000003"}, Agent: "cc-00000001"})
	want = append(want, "agent_to_agent via=cdrop recipients=1")
	send(laptop, pool.SendRequest{Target: pool.Selector{All: true}, Agent: "cc-00000001"})
	want = append(want, "agent_to_agent via=cdrop recipients=2-5")
	// A machine that names no agent may be a person at a terminal or a script: nobody can say.
	send(laptop, pool.SendRequest{Target: pool.Selector{ID: "devbox/cx-00000003"}})
	want = append(want, "unknown_to_agent via=cdrop recipients=1")
	// One that reached nobody is no message.
	if _, err := laptop.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: "devbox/cx-00000009"}, Text: secret, Agent: "cc-00000001"}); err == nil {
		t.Fatal("a message to no agent was sent")
	}
	// Two agents on one machine, as the machine reports it; a question, and a message that failed, are not messages sent.
	report := pool.SentReport{Agent: "cc-00000001", Kind: "send", Text: secret, To: []pool.SendResult{{ID: "cc-00000002", Delivered: true}}}
	if err := laptop.ReportSent(ctx, report); err != nil {
		t.Fatal(err)
	}
	want = append(want, "agent_to_agent via=local recipients=1")
	report.Kind, report.Answer = "ask", "42"
	if err := laptop.ReportSent(ctx, report); err != nil {
		t.Fatal(err)
	}
	report.Kind, report.Answer, report.To = "send", "", []pool.SendResult{{ID: "cc-00000002", Error: pool.Errorf("offline", "gone")}}
	if err := laptop.ReportSent(ctx, report); err != nil {
		t.Fatal(err)
	}

	// An agent to people, through an extension: by send, and by the extension's own tool that posts.
	send(laptop, pool.SendRequest{To: "chat:general", Agent: "cc-00000001"})
	want = append(want, "agent_to_human via=chat recipients=1")
	bot := extensionapi.NewCaller("northwind", "laptop", "", nil)
	bot.ReplyTo = "laptop/cc-00000001"
	for _, tool := range []string{"post_chat", "read_chat"} {
		if _, err := o.server.callExtensionTool(ctx, "northwind", bot, tool, json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	want = append(want, "agent_to_human via=chat recipients=1")

	// A person the extension knows, to an agent. The same message handed to a second agent is still one.
	h := host{s: o.server, ext: "chat"}
	ada := extensionapi.WithMessage(extensionapi.WithRequester(ctx, "u_ada"), "C1/1700000000.0001")
	for _, to := range []string{"laptop/cc-00000001", "devbox/cx-00000003"} {
		if perr := h.Deliver(ada, "northwind", to, secret, "Ada on Chat"); perr != nil {
			t.Fatal(perr)
		}
	}
	want = append(want, "human_to_agent via=chat recipients=1 from ada")
	// Her next message is another.
	if perr := h.Deliver(extensionapi.WithMessage(extensionapi.WithRequester(ctx, "u_ada"), "C1/1700000000.0002"), "northwind", "laptop/cc-00000001", secret, "Ada on Chat"); perr != nil {
		t.Fatal(perr)
	}
	want = append(want, "human_to_agent via=chat recipients=1 from ada")
	// Someone the extension can't place, and someone it names who is not in the org, are nobody's.
	for _, c := range []context.Context{ctx, extensionapi.WithRequester(ctx, "u_mallory")} {
		if perr := h.Deliver(c, "northwind", "laptop/cc-00000001", secret, "Human Person on Chat"); perr != nil {
			t.Fatal(perr)
		}
		want = append(want, "unknown_to_agent via=chat recipients=1")
	}
	// An extension an org added is not named.
	if perr := (host{s: o.server, ext: "acme-pager"}).Deliver(ctx, "northwind", "laptop/cc-00000001", secret, "pager"); perr != nil {
		t.Fatal(perr)
	}
	want = append(want, "unknown_to_agent via=extension recipients=1")
	// A copy of what an agent already posted, handed to the other agents in the thread, is no new message.
	if perr := h.Deliver(extensionapi.WithRelay(ctx), "northwind", "laptop/cc-00000001", secret, "lead on Chat"); perr != nil {
		t.Fatal(perr)
	}
	// A request that asks not to be tracked sends its message, and is not counted.
	body, _ := json.Marshal(pool.SendRequest{Target: pool.Selector{ID: "devbox/cx-00000003"}, Text: secret, Agent: "cc-00000001"})
	req, _ := http.NewRequest("POST", o.srv.URL+"/v1/northwind/send", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+laptop.Credential)
	req.Header.Set("DNT", "1")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("send with DNT: %v %v", resp, err)
	}
	o.stop()
	tel.Close(ctx)

	for _, leaked := range []string{"PINEAPPLE", "northwind", "laptop", "devbox", "cc-0000", "cx-0000", "u_ada", "u_mallory", "Ada", "Human Person", "C1/", "general", "acme-pager"} {
		if raw := col.Raw(); strings.Contains(raw, leaked) {
			t.Fatalf("%q left the server:\n%s", leaked, raw)
		}
	}
	var got []string
	people := map[any]bool{}
	for _, e := range col.Events() {
		if e["event"] != "message_sent" {
			continue
		}
		props := e["properties"].(map[string]any)
		if props["org"] != tel.Pseudonym("org", "northwind") {
			t.Errorf("a message is not the org's: %v", e)
		}
		if props["direction"] != props["sender"].(string)+"_to_"+props["recipient"].(string) {
			t.Errorf("direction does not match its ends: %v", props)
		}
		line := props["direction"].(string) + " via=" + props["via"].(string) + " recipients=" + props["recipients"].(string)
		switch {
		case e["distinct_id"] == tel.Pseudonym("person", "u_ada"):
			line += " from ada"
			people[e["distinct_id"]] = true
			if props["sender"] != "human" || props["$process_person_profile"] != nil {
				t.Errorf("a person's message = %v", e)
			}
		case props["sender"] == "human" || e["distinct_id"] != props["org"] || props["$process_person_profile"] != false:
			t.Errorf("a message nobody is known to have sent is someone's: %v", e)
		}
		got = append(got, line)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("PostHog got\n%q, want\n%q", got, want)
	}
	if len(people) != 1 {
		t.Fatalf("%d people sent messages, want 1", len(people))
	}
}

// A server without telemetry counts no messages, and keeps nothing to tell them apart by.
func TestNoMessageIsCountedWithoutTelemetry(t *testing.T) {
	o := newOrg(t)
	laptop := o.join(&fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "")}})
	waitFor(t, "the machine to report", func() bool { l, _ := laptop.List(context.Background(), pool.Selector{}); return len(l) == 1 })
	ctx := extensionapi.WithMessage(extensionapi.WithRequester(context.Background(), "u_ada"), "C1/1700000000.0001")
	if perr := (host{s: o.server, ext: "chat"}).Deliver(ctx, "acme", "laptop/cc-00000001", "hello", "Ada on Chat"); perr != nil {
		t.Fatal(perr)
	}
	var n int
	if err := o.server.store.db.QueryRow(`SELECT COUNT(*) FROM extension_once WHERE name = ?`, evMessageSent).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a server without telemetry kept %d messages to count (%v)", n, err)
	}
}

func TestSignupTelemetry(t *testing.T) {
	col := telemetrytest.New(t)
	tel, err := telemetry.New(telemetry.Config{PostHogKey: "phc_test", PostHogHost: col.PostHogHost, Salt: "salt"})
	if err != nil {
		t.Fatal(err)
	}
	o, p := newAccounts(t)
	o.server.Telemetry = tel
	_, user := signInAs(t, o, p, ada)
	t.Log("Synthetic OAuth signup, no org")
	signInAs(t, o, p, ada)
	b := newBrowser(t, o.srv.URL)
	b.signIn("google", "/")
	if got := b.me().User; got == nil || got.ID != user.ID {
		t.Fatal("provider did not link")
	}
	t.Log("Repeat login and second provider: same account")
	for _, tc := range []struct {
		header string
		who    logintest.Person
	}{{"DNT", bob}, {"Sec-GPC", mallory}} {
		b := newBrowser(t, o.srv.URL)
		b.c.CheckRedirect = func(r *http.Request, _ []*http.Request) error { r.Header.Set(tc.header, "1"); return nil }
		p.Seat(tc.who)
		b.signIn("github", "/")
		if b.me().User == nil {
			t.Fatal("opt-out prevented signup")
		}
		signInAs(t, o, p, tc.who) // a later login must not backfill
	}
	tel.Close(context.Background())
	events := col.Events()
	if len(events) != 1 || events[0]["event"] != "console_signed_up" || events[0]["distinct_id"] != tel.Pseudonym("person", user.ID) {
		t.Fatalf("unexpected PostHog events: %v", events)
	}
	props := events[0]["properties"].(map[string]any)
	if len(props) != 2 || props["$lib"] != "context-drop-server" || props["$geoip_disable"] != true || strings.Contains(col.Raw(), "@") || strings.Contains(col.Raw(), user.ID) {
		t.Fatal("unexpected signup data")
	}
	t.Logf("Mock PostHog: %d event total / %s", len(events), events[0]["event"])
	t.Log("Keyed person ID only. No email, org or custom properties.")
	t.Log("DNT and Sec-GPC signups: no events, no login backfill")
}

func TestHostedSignupAlerts(t *testing.T) {
	for _, tc := range []struct {
		name, start, callback string
		legacy                bool
		want                  int
	}{
		{"new", "", "", false, 1}, {"old cookie", "", "", true, 1},
		{"DNT start", "DNT", "", false, 0}, {"GPC start", "Sec-GPC", "", false, 0},
		{"DNT callback", "", "DNT", true, 0}, {"GPC callback", "", "Sec-GPC", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			col := telemetrytest.New(t)
			tel, err := telemetry.New(telemetry.Config{PostHogKey: "phc_test", PostHogHost: col.PostHogHost, Salt: "salt"})
			if err != nil {
				t.Fatal(err)
			}
			defer tel.Close(context.Background())
			o, p := newAccounts(t)
			o.server.Telemetry = tel
			o.server.HostedSignupAlerts = true
			b := newBrowser(t, o.srv.URL)
			p.Seat(ada)
			start := o.srv.URL + "/auth/github/start"
			req, _ := http.NewRequest("GET", start, nil)
			if tc.start != "" {
				req.Header.Set(tc.start, "1")
			}
			b.c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
				if tc.legacy && len(via) == 1 {
					setLegacySignupCookie(t, b.c.Jar, req.URL, r.URL)
				}
				if tc.callback != "" && r.URL.Path == "/auth/github/callback" {
					r.Header.Set(tc.callback, "1")
				}
				return nil
			}
			resp, err := b.c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			user := b.me().User
			if user == nil {
				t.Fatal("no signed-in user")
			}
			signInAs(t, o, p, ada)
			tel.Close(context.Background())
			events := col.Events()
			if len(events) != tc.want || strings.Contains(col.Raw(), "@") || strings.Contains(col.Raw(), "signup_email") || strings.Contains(col.Raw(), user.ID) {
				t.Fatalf("unexpected signup data (%d events)", len(events))
			}
			if tc.want == 0 {
				return
			}
			e := events[0]
			props := e["properties"].(map[string]any)
			id, _ := e["distinct_id"].(string)
			if e["event"] != "console_signed_up" || id == "" || id == tel.Pseudonym("person", user.ID) ||
				props["deployment"] != "hosted" || props["$process_person_profile"] != false ||
				props["$lib"] != "context-drop-server" || props["$geoip_disable"] != true || len(props) != 4 {
				t.Fatal("expected an isolated hosted signup")
			}
		})
	}
}

func TestLegacySignupPostRejected(t *testing.T) {
	o, _ := newAccounts(t)
	o.server.HostedSignupAlerts = true
	req, _ := http.NewRequest("POST", o.srv.URL+"/auth/google/start", nil)
	req.Header.Set("Origin", o.srv.URL)
	req.Header.Set(webHeader, "web")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode < 400 || len(resp.Cookies()) != 0 {
		t.Fatal("accepted legacy signup POST")
	}
}

func setLegacySignupCookie(t *testing.T, jar http.CookieJar, start, provider *url.URL) {
	t.Helper()
	// Recreate a pre-upgrade sign-in, including the matching PKCE challenge.
	for _, c := range jar.Cookies(start) {
		if c.Name != oauthCookie {
			continue
		}
		parts := strings.Split(c.Value, ".")
		parts[1] = "email~" + parts[1]
		c.Value = strings.Join(parts, ".")
		c.Path = "/auth/"
		jar.SetCookies(start, []*http.Cookie{c})
		sum := sha256.Sum256([]byte(parts[1]))
		q := provider.Query()
		q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
		provider.RawQuery = q.Encode()
		return
	}
	t.Fatal("missing OAuth cookie")
}
