package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/extensions"
	ext "contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/modkit"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	"contextdrop.dev/context-drop/mods/auth"
	authapi "contextdrop.dev/context-drop/mods/auth/api"
	hires "contextdrop.dev/context-drop/mods/hires/api"
	people "contextdrop.dev/context-drop/mods/people/api"
	perms "contextdrop.dev/context-drop/mods/permissions/api"
	"contextdrop.dev/context-drop/mods/storage"
	store "contextdrop.dev/context-drop/mods/storage/api"
	"contextdrop.dev/context-drop/sdk"
	"contextdrop.dev/context-drop/server"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jackc/pgx/v5"
)

// A member owns the hire. The organization owner grants and revokes access
// separately for that person and the worker. Hold a feed response in flight
// to verify that invalidation before the lease prevents delivery.
func TestFeedConsent(t *testing.T) {
	db := harness.FreshDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprintf(w, `{"access_token":%q}`, r.FormValue("code"))
			return
		}
		sub := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		fmt.Fprintf(w, `{"sub":%q,"email":%q,"email_verified":true,"name":%q}`, sub, sub+"@example.com", sub)
	}))
	defer provider.Close()
	login := auth.GoogleLogin("test", "test")
	login.TokenURL, login.UserURL = provider.URL+"/token", provider.URL+"/who"
	ts := httptest.NewUnstartedServer(nil)
	origin := "http://" + ts.Listener.Addr().String()
	entered, release := make(chan struct{}, 1), make(chan struct{})
	feed := modkit.Handle("hold fixture event", func(c modkit.Context, in ext.FeedInput) (ext.Feed, error) {
		out := ext.Feed{Generation: "00000000-0000-4000-8000-000000000111"}
		if in.Generation != "" {
			entered <- struct{}{}
			select {
			case <-release:
			case <-c.Done():
				return out, c.Err()
			}
			out.Cursor = 1
			out.Event = &extensions.Incoming{Provider: "slack", Target: "C", Account: "T", Kind: "message", Text: "only with consent"}
		}
		return out, nil
	})
	disconnect := modkit.Handle("disconnect", func(c modkit.Context, _ struct{}) (bool, error) {
		_, err := store.Query[bool](c, "disconnect", struct{}{})
		return err == nil, err
	})
	bundle := server.Bundle{
		Migrations: []string{`CREATE TABLE installation(generation uuid NOT NULL);
 INSERT INTO installation VALUES ('00000000-0000-4000-8000-000000000111')`},
		Statements: map[string]string{"disconnect": `DELETE FROM installation WHERE $1::jsonb IS NOT NULL`},
		Definition: modkit.Definition{Name: "slack", Version: "1.0.0", Requires: map[string]string{"storage": "1.1.0"}, Permissions: []string{store.QueryMethod}, Methods: map[string]modkit.Method{"feed": feed, "disconnect": disconnect}}}
	// Every concurrent writer needs its own connection to reach the
	// database lock, including on small CI machines.
	poolURL, err := url.Parse(db)
	if err != nil {
		t.Fatal(err)
	}
	q := poolURL.Query()
	q.Set("pool_max_conns", "12")
	poolURL.RawQuery = q.Encode()
	app, err := server.New(server.Config{PublicURL: origin, DatabaseURL: poolURL.String(), OwnerEmail: "owner@example.com", Logins: []*auth.Login{login}, AllowSignup: true, Bundles: []server.Bundle{bundle}})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ts.Config.Handler = app
	ts.Start()
	defer ts.Close()
	signin := func(name string) (modkit.Invoker, *http.Client) {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		client := &http.Client{Jar: jar, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Get(origin + "/auth/google/start")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		next, err := res.Location()
		if err != nil {
			t.Fatal(err)
		}
		res, err = client.Get(origin + "/auth/google/callback?code=" + name + "&state=" + next.Query().Get("state"))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		for _, cookie := range jar.Cookies(res.Request.URL) {
			if cookie.Name == auth.SessionCookie {
				cl, err := sdk.New(origin, cookie.Value)
				if err != nil {
					t.Fatal(err)
				}
				return cl.Invoker(ctx), client
			}
		}
		t.Fatal("login", name, res.Status)
		return nil, nil
	}
	admin, browser := signin("owner")
	if _, err := perms.Define(admin, perms.Role{Name: "feed_reader", Scopes: []perms.Scope{{Action: "invoke", Name: "slack.feed"}}}); err != nil {
		t.Fatal(err)
	}
	person, _ := signin("member")
	testQueueRevocation(t, ctx, db, origin, person)
	h, err := hires.Create(person, hires.CreateInput{Name: "member", Model: "offline"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := modkit.Invoke[string](person, "hires.workerKey", hires.ByID{ID: h.ID})
	if err != nil {
		t.Fatal(err)
	}
	client, err := sdk.New(origin, key)
	if err != nil {
		t.Fatal(err)
	}
	worker := client.Invoker(ctx)
	grant := func(id string) string {
		a, err := perms.Grant(admin, perms.GrantInput{Principal: id, Role: "feed_reader"})
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	workerAccess := grant(h.Agent)
	testOtherMachine(t, origin, browser, admin, person, worker, h)
	access := grant(h.Owner)
	if _, err := hires.Subscribe(person, hires.SubscribeInput{ID: h.ID, Provider: "slack", Target: "T/C", Kind: "message"}); err != nil {
		t.Fatal(err)
	}
	if _, err := perms.Revoke(admin, access); err != nil {
		t.Fatal(err)
	}
	if _, err := hires.Claim(worker, h.ID); err == nil {
		t.Fatal("owner lost permission")
	}
	if len(entered) > 0 {
		t.Fatal("provider read after owner revocation")
	}
	state, err := hires.GetSubscription(person, h.ID)
	if err != nil || state.Status != "unavailable" {
		t.Fatal(state, err)
	}
	if _, err := perms.Revoke(admin, workerAccess); err != nil {
		t.Fatal(err)
	}
	// Exercise independent parent grants on both sides of this subscription.
	parent := func(name, target string) (string, string) {
		delegator, _ := signin(name)
		identity, err := hires.Create(delegator, hires.CreateInput{Name: name, Model: "offline"})
		if err != nil {
			t.Fatal(err)
		}
		g, err := perms.Grant(admin, perms.GrantInput{Principal: identity.Owner, Role: "feed_reader", Delegable: true})
		if err != nil {
			t.Fatal(err)
		}
		d, err := perms.Delegate(delegator, perms.DelegateInput{Principal: target, Parent: g.ID, Scopes: []perms.Scope{{Action: "invoke", Name: "slack.feed"}}})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimPrefix(identity.Owner, "person:"), d.ID
	}
	ownerSource, access := parent("sender", h.Owner)
	workerSource, _ := parent("manager", h.Agent)
	claimDone := make(chan error, 1)
	binding := func() string {
		credentials, err := authapi.ListCredentials(person, authapi.ListInput{})
		if err != nil {
			t.Fatal(err)
		}
		var workerID string
		for _, cred := range credentials {
			if cred.IdentityID == h.Agent {
				workerID = cred.ID
			}
		}
		if workerID == "" {
			t.Fatal("missing worker binding")
		}
		return workerID
	}
	// Replace the worker while the original claim is waiting for the feed.
	// Both credentials use the same principal and only the new one may claim.
	go func() { _, err := hires.Claim(worker, h.ID); claimDone <- err }()
	select {
	case <-entered:
	case err := <-claimDone:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := authapi.Revoke(person, binding()); err != nil {
		t.Fatal(err)
	}
	replacement, err := modkit.Invoke[string](person, "hires.workerKey", hires.ByID{ID: h.ID})
	if err != nil {
		t.Fatal(err)
	}
	client, err = sdk.New(origin, replacement)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	release <- struct{}{}
	if err := <-claimDone; err == nil {
		t.Fatal("old claim used replacement credential")
	}
	// A socket claim must carry the replacement's own binding through dispatch.
	ws, _, err := websocket.Dial(ctx, origin+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + replacement}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	var connected core.Response
	if err := wsjson.Read(ctx, ws, &connected); err != nil || connected.Op != "connected" {
		t.Fatal(connected, err)
	}
	input, _ := json.Marshal(hires.ByID{ID: h.ID})
	if err := wsjson.Write(ctx, ws, core.Request{ID: "claim", Op: "invoke", Name: "hires.claim", Input: input}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := modkit.Invoke[bool](admin, "slack.disconnect", struct{}{}); err != nil {
		t.Fatal(err)
	}
	close(release)
	var reply core.Response
	if err := wsjson.Read(ctx, ws, &reply); err != nil || reply.ID != "claim" || reply.Error == nil {
		t.Fatal("stale generation leased after disconnect", reply, err)
	}
	if turns, err := hires.History(person, hires.HistoryInput{ID: h.ID}); err != nil || len(turns) != 1 {
		t.Fatal("stale event stored", err)
	}

	// Simulate a fresh installation for the commit regression. A deferred
	// constraint trigger stops PostgreSQL in COMMIT after the statement returned.
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, `INSERT INTO `+storage.SchemaName("org", "slack")+`.installation VALUES ('00000000-0000-4000-8000-000000000111');
 CREATE FUNCTION public.delay_claim() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
 -- Simulate a late commit even when the driver sends a cancellation.
 LOOP
 BEGIN
 PERFORM pg_advisory_xact_lock(761215);
 RETURN NEW;
 EXCEPTION WHEN query_canceled THEN NULL;
 END;
 END LOOP;
 END $$;
 CREATE CONSTRAINT TRIGGER delay_claim AFTER INSERT ON `+storage.SchemaName("org", "hires")+`.turns
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.delay_claim();
 SELECT pg_advisory_lock(761215)`); err != nil {
		t.Fatal(err)
	}
	if _, err := hires.Subscribe(person, hires.SubscribeInput{ID: h.ID, Provider: "slack", Target: "T/C", Kind: "message"}); err != nil {
		t.Fatal(err)
	}
	request, abort := context.WithCancel(ctx)
	defer abort()
	go func() { _, err := hires.Claim(client.Invoker(request), h.ID); claimDone <- err }()
	var committing int32
	for {
		if err := conn.QueryRow(ctx, `SELECT coalesce(max(pid),0) FROM pg_stat_activity WHERE pg_backend_pid()=ANY(pg_blocking_pids(pid)) AND lower(query)='commit'`).Scan(&committing); err != nil {
			t.Fatal(err)
		}
		if committing != 0 {
			break
		}
		select {
		case err := <-claimDone:
			t.Fatal("did not reach COMMIT", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	abort()
	if err := <-claimDone; err == nil {
		t.Fatal("cancelled call returned work")
	}
	// All independent mutations must wait on the unresolved transaction,
	// even though the worker has already disconnected.
	workerID := binding()
	const writers = 6
	mutations := make(chan error, writers)
	go func() { _, err := authapi.Revoke(person, workerID); mutations <- err }()
	go func() { _, err := people.Delete(admin, ownerSource); mutations <- err }()
	go func() { _, err := people.Delete(admin, workerSource); mutations <- err }()
	go func() { _, err := people.Delete(admin, strings.TrimPrefix(h.Owner, "person:")); mutations <- err }()
	go func() { _, err := modkit.Invoke[bool](admin, "slack.disconnect", struct{}{}); mutations <- err }()
	go func() { _, err := perms.Revoke(admin, access); mutations <- err }()
	for {
		var blocked int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1::int=ANY(pg_blocking_pids(pid))`, committing).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked >= writers {
			break
		}
		select {
		case err := <-mutations:
			t.Fatal("invalidation overtook unresolved commit", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock(761215)"); err != nil {
		t.Fatal(err)
	}
	for range writers {
		if err := <-mutations; err != nil {
			t.Fatal(err)
		}
	}
}

// An explicit grant by a hire owner cannot authorize someone else's device.
func testOtherMachine(t *testing.T, origin string, browser *http.Client, admin, person, worker modkit.Invoker, h hires.Hire) {
	post := func(path, body string, out any) {
		req, err := http.NewRequestWithContext(t.Context(), "POST", origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		res, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(path, res.Status)
		}
		if out != nil {
			if err := json.NewDecoder(res.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var start struct{ Code, Poll string }
	post("/auth/device/start", `{"machine":"admin"}`, &start)
	post("/auth/device/approve", fmt.Sprintf(`{"code":%q}`, start.Code), nil)
	var device struct {
		Credential string
		MachineID  string `json:"machine_id"`
	}
	post("/auth/device/poll", fmt.Sprintf(`{"poll":%q}`, start.Poll), &device)
	client, err := sdk.New(origin, device.Credential)
	if err != nil {
		t.Fatal(err)
	}
	machine := client.Invoker(t.Context())
	if _, err := machine.Invoke("machines.register", json.RawMessage(`{"name":"admin"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := perms.Define(admin, perms.Role{Name: "launch", Scopes: []perms.Scope{{Action: "invoke", Name: agents.HireStart}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := perms.Grant(admin, perms.GrantInput{Principal: h.Agent, Role: "launch"}); err != nil {
		t.Fatal(err)
	}
	target := "machine:" + device.MachineID + "/codex"
	if _, err := hires.SetTools(person, hires.SetToolsInput{ID: h.ID, Tools: []hires.Grant{{Sender: h.Owner, Method: agents.HireStart, Target: target}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hires.Send(person, hires.SendInput{ID: h.ID, Text: "test"}); err != nil {
		t.Fatal(err)
	}
	work, err := hires.Claim(worker, h.ID)
	if err != nil || len(work.Tools) != 1 {
		t.Fatal(err)
	}
	if _, err := hires.Tool(worker, hires.ToolInput{ID: h.ID, Lease: work.Lease, Target: target, Method: agents.HireStart, Text: "test"}); err == nil {
		t.Fatal("cross-owner launch")
	}
	if p, err := agents.Poll(machine); err != nil || p.Work != nil {
		t.Fatal("unexpected machine launch", err)
	}
	if _, err := hires.Finish(worker, hires.FinishInput{ID: h.ID, Lease: work.Lease, Failed: true}); err != nil {
		t.Fatal(err)
	}
}

// Let HTTP authenticate against the previous committed version, then commit
// revocation while the queue claim is waiting on the credential row.
func testQueueRevocation(t *testing.T, ctx context.Context, db, origin string, owner modkit.Invoker) {
	t.Helper()
	h, err := hires.Create(owner, hires.CreateInput{Name: "queue", Model: "offline"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := modkit.Invoke[string](owner, "hires.workerKey", hires.ByID{ID: h.ID})
	if err != nil {
		t.Fatal(err)
	}
	c, err := sdk.New(origin, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hires.Send(owner, hires.SendInput{ID: h.ID, Text: "private"}); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, "UPDATE "+storage.SchemaName("org", "auth")+".credentials SET revoked_at=now() WHERE kind='agent' AND label=$1", h.ID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatal(tag, err)
	}
	done := make(chan error, 1)
	go func() { _, err := hires.Claim(c.Invoker(ctx), h.ID); done <- err }()
	for {
		var blocked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatal("queue claim passed unresolved revocation", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("revoked worker received queued work")
	}
}
