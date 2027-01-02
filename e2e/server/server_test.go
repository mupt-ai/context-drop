package server_test

import (
	"bytes"
	"context"
	local "contextdrop.dev/context-drop/client"
	"contextdrop.dev/context-drop/cmd/cdrop-migrate/migration"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/extensions"
	ext "contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/extensions/slack"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	hires "contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/worker"
	machines "contextdrop.dev/context-drop/mods/machines/api"
	messages "contextdrop.dev/context-drop/mods/messages/api"
	"contextdrop.dev/context-drop/sdk"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/jackc/pgx/v5"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/organizations"
	"contextdrop.dev/context-drop/server"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestOwnerSession(t *testing.T)    { testSession(t, false) }
func TestSignupDirectory(t *testing.T) { testSession(t, true) }
func testSession(t *testing.T, directory bool) {
	db := harness.FreshDatabase(t)
	cfg, err := pgx.ParseConfig(db)
	if err != nil {
		t.Fatal(err)
	}
	imported := !directory && filepath.IsAbs(cfg.Host) && cfg.Port == 5432
	if imported {
		snapshot, err := os.ReadFile("testdata/import.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := migration.Run(t.Context(), bytes.NewReader(snapshot), migration.Options{Org: "fixture", Socket: cfg.Host, Database: cfg.Database, Apply: true}); err != nil {
			t.Fatal(err)
		}
	}
	posting, releasePost := make(chan struct{}), make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slack-token":
			if r.FormValue("code") != "install" || r.FormValue("client_secret") != "local" {
				t.Error("invalid exchange")
			}
			fmt.Fprint(w, `{"ok":true,"access_token":"bot","team":{"id":"T"},"bot_user_id":"B"}`)
		case "/api/conversations.history":
			switch r.URL.Query().Get("channel") {
			case "C429":
				http.Error(w, "sensitive diagnostic", 429)
				return
			case "C502":
				http.Error(w, "sensitive diagnostic", 502)
				return
			case "C403":
				http.Error(w, "sensitive diagnostic", 403)
				return
			}
			if r.Header.Get("Authorization") != "Bearer bot" || r.URL.Query().Get("channel") != "C" {
				t.Error("unexpected history request")
			}
			fmt.Fprint(w, `{"ok":true,"messages":[{"ts":"111","text":"offline response"}]}`)
		case "/api/chat.postMessage":
			var m map[string]string
			if r.Header.Get("Authorization") != "Bearer bot" || json.NewDecoder(r.Body).Decode(&m) != nil || m["channel"] != "C" || m["thread_ts"] != "111" || (m["text"] != "response" && m["text"] != "rotate") {
				t.Error("unexpected post")
			}
			if m["text"] == "rotate" {
				close(posting)
				select {
				case <-releasePost:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprint(w, `{"ok":true,"ts":"222"}`)
		case "/token":
			if r.FormValue("code") == "member" {
				fmt.Fprint(w, `{"access_token":"member"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"synthetic"}`)
		case "/who":
			if r.Header.Get("Authorization") == "Bearer member" {
				fmt.Fprint(w, `{"sub":"member","email":"member@example.com","email_verified":true}`)
				return
			}
			fmt.Fprint(w, `{"sub":"owner","email":"owner@example.com","email_verified":true,"name":"Test Owner"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	login := auth.GoogleLogin("test", "test")
	login.TokenURL = provider.URL + "/token"
	login.UserURL = provider.URL + "/who"
	ts := httptest.NewUnstartedServer(nil)
	origin := "http://" + ts.Listener.Addr().String()
	cfgSlack := extensions.Config{Transport: readTimeoutFixture{}, AuthorizeURL: provider.URL + "/install", TokenURL: provider.URL + "/slack-token", APIURL: provider.URL + "/api", RedirectURL: origin + "/slack/oauth", ClientID: "app", ClientSecret: "local", WebhookSecret: "hook", Key: bytes.Repeat([]byte("k"), 32)}
	bundle := server.Bundle{Definition: slack.Mod(cfgSlack), Migrations: slack.Migrations(), Statements: slack.Statements()}
	provisioned := make(chan organizations.Job, 1)
	ready := make(chan struct{})
	bundles := []server.Bundle{bundle, mailingBundle("mailing", true), mailingBundle("limited", false)}
	if directory {
		bundles = nil
	}
	app, err := server.New(server.Config{HirePlans: fixturePlans(t, directory), DirectoryOnly: directory, AllowSignup: directory, OrganizationDomain: "teams.example.org", Provision: func(ctx context.Context, job organizations.Job) error {
		select {
		case provisioned <- job:
			if directory {
				select {
				case <-ready:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, Bundles: bundles, PublicURL: origin, DatabaseURL: db, OwnerEmail: "owner@example.com", Logins: []*auth.Login{login}})
	if err != nil {
		t.Fatal(err)
	}
	sockets := make(chan net.Conn, 8)
	ts.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			select {
			case sockets <- c:
			default:
			}
		}
	}
	defer func() {
		if app != nil {
			app.Close()
		}
	}()
	ts.Config.Handler = app
	ts.Start()
	defer ts.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 5 * time.Second}
	request := func(method, path, body, from string, status int) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", from)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		if res.StatusCode != status {
			t.Fatalf("%s got %d want %d", path, res.StatusCode, status)
		}
		return res
	}
	next, err := request("GET", "/auth/google/start", "", "", 302).Location()
	if err != nil {
		t.Fatal(err)
	}
	request("GET", "/auth/google/callback?code=fake&state="+next.Query().Get("state"), "", "", 302)
	if imported {
		b, err := io.ReadAll(request("GET", "/auth/session", "", origin, 200).Body)
		if err != nil || !bytes.Contains(b, []byte("person:"+migration.PersonID("fixture", "u_00112233445566778899aabb"))) {
			t.Fatal("verified sign-in did not reuse the imported identity", err)
		}
	}
	request("POST", "/invoke", "{}", "https://other.example", 403)
	res := request("GET", "/discover", "", origin, 200)
	data, _ := io.ReadAll(res.Body)
	if !directory && (!bytes.Contains(data, []byte("x-cdrop-settings")) || !bytes.Contains(data, []byte("permissions.grant")) || bytes.Contains(data, []byte("storage.query"))) {
		t.Fatalf("unexpected owner discovery %.200s", data)
	}
	page, err := io.ReadAll(request("GET", "/console/", "", "", 200).Body)
	if err != nil || !bytes.Contains(page, []byte("/auth/google/start")) || bytes.Contains(page, []byte("/auth/github/start")) {
		t.Fatal("unexpected sign-in links", err)
	}
	sessionCall := func(name string, input any, out any) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"name": name, "input": input})
		if err != nil {
			t.Fatal(err)
		}
		res := request("POST", "/invoke", string(payload), origin, 200)
		var r core.Response
		if err := json.NewDecoder(res.Body).Decode(&r); err != nil || r.Error != nil {
			t.Fatal(name, err, r.Error)
		}
		if err := json.Unmarshal(r.Result, out); err != nil {
			t.Fatal(err)
		}
	}
	createOrg := func(t *testing.T, email string) organizations.Organization {
		t.Helper()
		var org organizations.Organization
		sessionCall("organizations.create", map[string]string{"slug": "apricot"}, &org)
		if org.URL != "https://apricot.teams.example.org" {
			t.Fatal("wrong organization origin")
		}
		select {
		case job := <-provisioned:
			if job.OwnerEmail != email || job.URL != org.URL || job.ID == "" {
				t.Fatal("provisioner did not receive verified owner and stable job")
			}
		case <-time.After(12 * time.Second):
			t.Fatal("provisioner not called")
		}
		return org
	}
	if directory {
		if bytes.Contains(data, []byte("people.list")) {
			t.Fatal("directory exposed people")
		}
		client.Jar, _ = cookiejar.New(nil)

		next, err := request("GET", "/auth/google/start", "", "", 302).Location()
		if err != nil {
			t.Fatal(err)
		}
		request("GET", "/auth/google/callback?code=member&state="+next.Query().Get("state"), "", "", 302)
		data, _ := io.ReadAll(request("GET", "/discover", "", origin, 200).Body)
		if !bytes.Contains(data, []byte("organizations.create")) || bytes.Contains(data, []byte("people.list")) {
			t.Fatal("member should be able to create organizations but not list other users")
		}
		org := createOrg(t, "member@example.com")
		path := "/.well-known/cdrop/tenants/" + org.Slug
		request("GET", path, "", "", 404)
		close(ready)
		deadline := time.Now().Add(5 * time.Second)
		for {
			var listed []organizations.Organization
			sessionCall("organizations.list", struct{}{}, &listed)
			if len(listed) == 1 && listed[0].Status == "ready" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("organization not ready")
			}
			time.Sleep(25 * time.Millisecond)
		}
		res, err := http.Get(origin + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var public map[string]any
		if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&public) != nil || len(public) != 1 || public["origin"] != org.URL {
			t.Fatalf("unexpected public lookup: %d %v", res.StatusCode, public)
		}
		var rows []organizations.Organization
		sessionCall("organizations.list", struct{}{}, &rows)
		if len(rows) != 1 || rows[0].Slug != org.Slug {
			t.Fatal(rows)
		}
		client.Jar = jar
		sessionCall("organizations.list", struct{}{}, &rows)
		if len(rows) != 0 {
			t.Fatal("controller owner saw another person's organizations")
		}
		return
	}
	ownerCall := sessionCall
	t.Run("CreateOrganization", func(t *testing.T) { createOrg(t, "owner@example.com") })
	if imported {
		t.Run("ImportedHire", func(t *testing.T) {
			var list []hires.Hire
			ownerCall("hires.list", hires.ListInput{}, &list)
			if len(list) != 1 || list[0].Name != "Imported" || list[0].State != "paused" || list[0].Delegate != "" || list[0].Submitted != 0 {
				t.Fatal("expected one paused imported hire without delegation or queued work")
			}
			id := hires.ByID{ID: list[0].ID}
			ownerCall("hires.resume", id, new(hires.Hire))
			var key string
			ownerCall("hires.workerKey", id, &key)
			client, err := sdk.New(origin, key)
			if err != nil {
				t.Fatal(err)
			}
			ownerCall("hires.send", hires.SendInput{ID: id.ID, Text: "first native turn"}, new(hires.Turn))
			turn, err := worker.RunOne(t.Context(), client.Invoker(t.Context()), id.ID, func(_ context.Context, job worker.Job) (worker.Result, error) {
				if job.Memory.Text != "Approved summary" || job.Instructions != "Review changes" || job.Model != "synthetic" || job.Tools != nil || job.Turn.Text != "first native turn" {
					return worker.Result{}, fmt.Errorf("unexpected imported worker inputs")
				}
				return worker.Result{Reply: "done", Memory: "Updated summary"}, nil
			})
			if err != nil || turn.Reply != "done" {
				t.Fatal("first native turn", err)
			}
			var memory hires.Memory
			ownerCall("hires.readMemory", id, &memory)
			if memory.Text != "Updated summary" {
				t.Fatal("owner did not see the worker's memory update")
			}
		})
	}
	// Exercise the optional Slack bundle through the signed-in owner session.
	{
		install := func() {
			var a ext.Authorization
			ownerCall("slack.connect", struct{}{}, &a)
			u, err := url.Parse(a.URL)
			if err != nil || u.Query().Get("state") == "" {
				t.Fatal("missing state")
			}
			request("GET", "/slack/oauth?code=install&state="+url.QueryEscape(u.Query().Get("state")), "", "", 204)
		}
		install()
		payload := `{"team_id":"T","event_id":"E","type":"event_callback","event":{"type":"message","text":"hello","user":"U","channel":"C","ts":"111"}}`
		postEvent := func(payload string) {
			r, err := http.NewRequestWithContext(t.Context(), "POST", origin+"/slack/webhook", strings.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			stamp := fmt.Sprint(time.Now().Unix())
			mac := hmac.New(sha256.New, []byte("hook"))
			fmt.Fprintf(mac, "v0:%s:%s", stamp, payload)
			r.Header.Set("X-Slack-Request-Timestamp", stamp)
			r.Header.Set("X-Slack-Signature", fmt.Sprintf("v0=%x", mac.Sum(nil)))
			resp, err := ts.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 204 {
				t.Fatal(resp.Status)
			}
		}
		postEvent(payload)
		var events []ext.Envelope
		ownerCall("slack.incoming", ext.Cursor{}, &events)
		if len(events) != 1 || events[0].Event.Text != "hello" {
			t.Fatal(events)
		}
		testProviderHire(t, origin, ownerCall, events[0].ID, posting, releasePost)

		var receipt ext.Receipt
		ownerCall("slack.reply", ext.ReplyInput{ID: events[0].ID, Text: "response"}, &receipt)
		if receipt.ID != "222" {
			t.Fatal(receipt)
		}
		t.Run("Feed", func(t *testing.T) {
			testFeed(t, db, origin, ownerCall, postEvent, install, func() {
				ownerCall("slack.disconnect", struct{}{}, new(ext.Status))
				install()
			})
		})
	}
	t.Run("HireMachine", func(t *testing.T) { testHireMachine(t, origin, ownerCall, request) })
	testHireWorker(t, origin, ownerCall)
	t.Run("SubscriptionWorker", func(t *testing.T) { testSubscriptionWorker(t, origin, ownerCall) })
	t.Run("HireTools", func(t *testing.T) { testHireTools(t, origin, ownerCall) })
	var hire hires.Hire
	ownerCall("hires.create", hires.CreateInput{Name: "Fixture", Model: "synthetic"}, &hire)
	var token string
	ownerCall("hires.workerKey", hires.ByID{ID: hire.ID}, &token)
	t.Run("worker credentials", func(t *testing.T) { testWorkerCredentials(t, db, origin, jar, app) })
	var turn hires.Turn
	ownerCall("hires.send", hires.SendInput{ID: hire.ID, Text: "remember apple"}, &turn)
	runner, err := sdk.New(origin, token)
	if err != nil {
		t.Fatal(err)
	}
	completed, err := worker.RunOne(t.Context(), runner.Invoker(t.Context()), hire.ID, func(ctx context.Context, job worker.Job) (worker.Result, error) {
		return worker.Result{Reply: "saved", Memory: job.Turn.Text}, nil
	})
	if err != nil || completed.Reply != "saved" {
		t.Fatal(err, completed)
	}
	var memory hires.Memory
	ownerCall("hires.readMemory", hires.ByID{ID: hire.ID}, &memory)
	if memory.Text != "remember apple" || memory.Revision != 1 {
		t.Fatal(memory)
	}
	ownerCall("hires.fire", hires.ByID{ID: hire.ID}, &hire)
	if _, err := runner.Discover(t.Context()); err == nil {
		t.Fatal("fired worker can still authenticate")
	}

	// A real client approves a device in the same browser session and
	// reaches the registered machine over the private daemon socket.
	dir, err := os.MkdirTemp("/tmp", "cd-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	store, err := local.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := store.Login(t.Context(), origin, "laptop", func(link, code string) {
		if !strings.HasPrefix(link, origin+"/auth/device") {
			t.Fatal(link)
		}
		request("POST", "/auth/device/approve", fmt.Sprintf(`{"code":%q}`, code), origin, 200)
	})
	if err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- store.Serve(run, origin) }()
	daemon, err := store.Local(run, profile)
	if err != nil {
		t.Fatal(err)
	}
	for {
		m, err := machines.Get(daemon, strings.TrimPrefix(profile.Machine, "machine:"))
		if err == nil && m.Online && m.Name == "laptop" {
			break
		}
		select {
		case err := <-done:
			t.Fatal("daemon exited", err)
		case <-run.Done():
			t.Fatal("no machine heartbeat", err)
		case <-time.After(30 * time.Millisecond):
		}
	}
	if _, err := daemon.Invoke("permissions.grant", []byte("{}")); err == nil {
		t.Fatal("machine has admin rights")
	}
	work, err := agents.Register(daemon, agents.Launch{Kind: "codex", Name: "fake"})
	if err != nil || work.Token == "" {
		t.Fatal("agent registration", err)
	}
	agentStatus := func(want int) {
		req, _ := http.NewRequest("GET", origin+"/discover", nil)
		req.Header.Set("Authorization", "Bearer "+work.Token)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		if r.StatusCode != want {
			t.Fatalf("agent HTTP status %d, want %d", r.StatusCode, want)
		}
	}
	agentStatus(200)
	// Both agents subscribe. Only the recipient observes the wakeup.
	second, err := agents.Register(daemon, agents.Launch{Kind: "pi", Name: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	subscribe := func(token string) *websocket.Conn {
		ws, _, err := websocket.Dial(run, origin+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.CloseNow() })
		var hello core.Response
		if err := wsjson.Read(run, ws, &hello); err != nil || hello.Op != "connected" {
			t.Fatal(err)
		}
		if err := wsjson.Write(run, ws, core.Request{ID: "sub", Op: "subscribe", Name: "messages.available"}); err != nil {
			t.Fatal(err)
		}
		var ack core.Response
		if err := wsjson.Read(run, ws, &ack); err != nil || ack.Error != nil {
			t.Fatal(err, ack.Error)
		}
		return ws
	}
	watch, cancelWatch := context.WithCancel(run)
	defer cancelWatch()
	wake := make(chan struct{}, 1)
	watchDone := make(chan error, 1)
	go func() { watchDone <- local.WatchMailbox(watch, origin, work.Token, wake) }()
	waitWake := func() {
		t.Helper()
		select {
		case <-wake:
		case err := <-watchDone:
			t.Fatal("watch stopped", err)
		case <-run.Done():
			t.Fatal(run.Err())
		}
	}
	waitWake() // Subscription acknowledged, check for offline mail.
	recipient := subscribe(work.Token)
	other := subscribe(second.Token)
	sent, err := messages.Ask(daemon, messages.AskInput{To: work.Agent.ID, Body: "ready?"})
	if err != nil || len(sent) != 1 {
		t.Fatal(err)
	}
	waitWake() // The live notification also wakes this agent's consumer.
	cancelWatch()
	select {
	case <-watchDone:
	case <-run.Done():
		t.Fatal(run.Err())
	}
	var event core.Response
	if err := wsjson.Read(run, recipient, &event); err != nil || event.Op != "event" || string(event.Input) != fmt.Sprintf("%q", sent[0].ID) {
		t.Fatal(err, event)
	}
	// A bundle forwarding mail must preserve the same private wakeup.
	body, err := json.Marshal(map[string]any{"name": "mailing.forward", "input": messages.SendInput{To: work.Agent.ID, Body: "via bundle"}})
	if err != nil {
		t.Fatal(err)
	}
	var result struct{ Result []messages.Message }
	if err := json.NewDecoder(request("POST", "/invoke", string(body), origin, 200).Body).Decode(&result); err != nil || len(result.Result) != 1 {
		t.Fatal(err, result)
	}
	var wakeup core.Response
	if err := wsjson.Read(run, recipient, &wakeup); err != nil || wakeup.Op != "event" || string(wakeup.Input) != fmt.Sprintf("%q", result.Result[0].ID) {
		t.Fatal("missing private bundle wakeup", err, wakeup)
	}
	if err := wsjson.Write(run, other, core.Request{ID: "before", Op: "invoke", Name: "messages.inbox", Input: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	var empty core.Response
	if err := wsjson.Read(run, other, &empty); err != nil || empty.ID != "before" || string(empty.Result) != "[]" {
		t.Fatal("cross-mailbox delivery", err, empty)
	}
	if _, err := agents.Report(daemon, agents.ReportInput{ID: second.Agent.ID, State: "stopped"}); err != nil {
		t.Fatal(err)
	}

	if _, err := agents.Report(daemon, agents.ReportInput{ID: work.Agent.ID, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	agentStatus(401)

	stop()
	<-done
	if os.Getenv("CDROP_TEST_LIVE_DELIVERY") == "1" {
		t.Run("LiveDelivery", func(t *testing.T) { liveDelivery(t, dir, store, profile, ownerCall) })
	}
	for len(sockets) > 0 {
		<-sockets
	}
	t.Run("WorkerReconnect", func(t *testing.T) {
		workerReconnect(t, store, profile, dir, sockets, request)
	})
	var afterRestart map[string]int
	t.Run("MachineRevocation", func(t *testing.T) { afterRestart = machineRevocation(t, origin, db, request) })
	if _, err := store.Logout(origin); err != nil {
		t.Fatal(err)
	}
	again, err := store.Login(t.Context(), origin, "laptop", func(link, code string) {
		request("POST", "/auth/device/approve", fmt.Sprintf(`{"code":%q}`, code), origin, 200)
	})
	if err != nil || again.Machine == profile.Machine {
		t.Fatal("re-enroll", err)
	}
	id := strings.TrimPrefix(profile.Machine, "machine:")
	for _, name := range []string{"auth.revoke", "machines.get"} {
		body := fmt.Sprintf(`{"name":%q,"input":{"id":%q}}`, name, id)
		var frame core.Response
		if err := json.NewDecoder(request("POST", "/invoke", body, origin, 200).Body).Decode(&frame); err != nil || frame.Error != nil {
			t.Fatal(name, err, frame.Error)
		}
		if name == "machines.get" {
			var m machines.Machine
			if json.Unmarshal(frame.Result, &m) != nil || m.ID != id || m.Online {
				t.Fatal("revoked device online", m)
			}
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	connect := func() *websocket.Conn {
		t.Helper()
		next, err := request("GET", "/auth/google/start", "", "", 302).Location()
		if err != nil {
			t.Fatal(err)
		}
		request("GET", "/auth/google/callback?code=fake&state="+next.Query().Get("state"), "", "", 302)
		request("POST", "/invoke", "{}", "https://other.example", 403)
		res := request("GET", "/discover", "", origin, 200)
		data, _ := io.ReadAll(res.Body)
		if !bytes.Contains(data, []byte("permissions.grant")) || bytes.Contains(data, []byte("storage.query")) {
			t.Fatalf("unexpected owner discovery %.200s", data)
		}
		headers := http.Header{"Origin": {origin}}
		for _, cookie := range jar.Cookies(res.Request.URL) {
			headers.Add("Cookie", cookie.String())
		}
		ws, _, err := websocket.Dial(ctx, origin+"/ws", &websocket.DialOptions{HTTPHeader: headers})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.CloseNow() })
		var hello core.Response
		if err := wsjson.Read(ctx, ws, &hello); err != nil || hello.Op != "connected" {
			t.Fatal(err, hello.Op)
		}
		return ws
	}
	survivor := connect()
	ws := connect()
	issue := func(name string, input any, out any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"name": name, "input": input})
		var frame core.Response
		if err := json.NewDecoder(request("POST", "/invoke", string(payload), origin, 200).Body).Decode(&frame); err != nil || frame.Error != nil {
			t.Fatal(name, err, frame.Error)
		}
		if err := json.Unmarshal(frame.Result, out); err != nil {
			t.Fatal(err)
		}
	}
	policyRecovery(t, db, origin, request)
	var key auth.Issued
	issue("auth.createKey", map[string]string{"label": "reader"}, &key)
	checkComposition(t, app, issue, key)
	scopes := []map[string]string{{"action": "invoke", "name": "people.list"}}
	var ignored any
	issue("permissions.define", map[string]any{"name": "reader", "scopes": scopes}, &ignored)
	var grant struct{ ID string }
	issue("permissions.grant", map[string]any{"role": "reader", "principal": "person:" + key.Credential.PersonID, "delegable": true}, &grant)
	issue("permissions.delegate", map[string]any{"parent": grant.ID, "principal": key.Credential.IdentityID, "scopes": scopes}, &ignored)
	request("POST", "/auth/logout", "", origin, 204)
	if _, _, err := ws.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("logout did not disconnect socket", err)
	}
	request("GET", "/discover", "", origin, 401)
	// No reauthentication should be necessary on the first session.
	q := core.Request{ID: "1", Op: "invoke", Name: "people.list", Input: json.RawMessage("{}")}
	if err := wsjson.Write(ctx, survivor, q); err != nil {
		t.Fatal(err)
	}
	var out core.Response
	if err := wsjson.Read(ctx, survivor, &out); err != nil || !bytes.Contains(out.Result, []byte("Test Owner")) {
		t.Fatal(err, out.Error)
	}

	// Restart without authenticating the delegating user or using the key first.
	ts.Close()
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	app = nil
	restarted, err := server.New(server.Config{PublicURL: origin, DatabaseURL: db, OwnerEmail: "owner@example.com", Logins: []*auth.Login{login}})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	for token, want := range afterRestart {
		req := httptest.NewRequest("GET", "/discover", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		restarted.ServeHTTP(res, req)
		if res.Code != want {
			t.Errorf("after restart got %d want %d", res.Code, want)
		}
	}
	r := httptest.NewRequest("POST", "/invoke", strings.NewReader(`{"name":"people.list","input":{}}`))
	r.Header.Set("Authorization", "Bearer "+key.Token)
	w := httptest.NewRecorder()
	restarted.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Test Owner") {
		t.Fatal("delegation after restart", w.Code, w.Body.String())
	}
}
