package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/linear"
	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestStandaloneLinearEndToEndThroughOrgServer(t *testing.T) {
	fl := &fakeLinear{}
	linAPI := httptest.NewServer(fl)
	t.Cleanup(linAPI.Close)

	linDB, err := db.Open(filepath.Join(t.TempDir(), "linear.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = linDB.Close() })
	linStore, err := linear.OpenStore(linDB, "linear-own-seal-key")
	if err != nil {
		t.Fatal(err)
	}

	extSecret := "linear-ext-hmac-secret"
	hostSecret := "core-ext-host-secret"
	hostClient := &linear.HTTPHostClient{HostSecret: hostSecret}
	linExt := &linear.Ext{
		ClientID:      "lin-cid",
		ClientSecret:  "lin-cs",
		WebhookSecret: "app-hook",
		API:           linAPI.URL,
		TokenURL:      linAPI.URL + "/oauth/token",
		Store:         linStore,
		HostAPI:       hostClient,
	}
	linSrv := httptest.NewServer(linExt.NewHTTPHandler(linear.HTTPConfig{Secret: extSecret}))
	t.Cleanup(linSrv.Close)

	// Build a real orgserver with accounts + NO bundled Linear extension; register standalone Linear via RemoteBinding.
	store, err := OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey("core-seal-key")
	p := logintest.New()
	t.Cleanup(p.Close)
	s := New(store, "admin", nil)
	s.ExtSecret = hostSecret
	s.Logins = []*Login{GitHubLogin(p.ClientID, p.ClientSecret, p.URL, p.URL+"/api")}

	m, err := extensions.FetchManifest(context.Background(), linSrv.Client(), linSrv.URL, extSecret)
	if err != nil {
		t.Fatalf("FetchManifest: %v", err)
	}
	if err := s.RegisterRemoteExtension(linSrv.URL, extSecret, m, m.Needs); err != nil {
		t.Fatalf("RegisterRemoteExtension: %v", err)
	}

	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.PublicURL = srv.URL
	s.Loopback = srv.URL
	linExt.PublicURL = srv.URL
	hostClient.BaseURL = srv.URL
	hostClient.Client = srv.Client()

	console := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	s.ConsoleURL = console
	linExt.ConsoleURL = console
	callback := srv.URL + "/v1/linear/oauth"

	signIn := func(who logintest.Person) *browser {
		b := newBrowser(t, console)
		p.Seat(who)
		if at := b.signIn("github", "/"); at.Fragment != "" || b.me().User == nil {
			t.Fatalf("sign in %s: %s", who.Name, at)
		}
		return b
	}
	a, b := signIn(ada), signIn(bob)
	if code := a.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("create lab: %d", code)
	}
	var inv struct{ URL string }
	a.call("POST", "people/invite?org=lab", true, nil, &inv)
	if code := b.call("POST", "join/"+path.Base(inv.URL), true, nil, nil); code != http.StatusOK {
		t.Fatalf("bob join lab: %d", code)
	}

	// Join a laptop agent to lab.
	var machineInv struct{ Token string }
	if code := a.call("POST", "invite?org=lab", true, nil, &machineInv); code != http.StatusCreated {
		t.Fatalf("create machine invite: %d", code)
	}
	o := &org{t: t, server: s, srv: srv, token: machineInv.Token}
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.join(laptop)
	waitFor(t, "laptop agents", func() bool { return len(s.agents("lab")) == 1 })

	// 1. Before connecting Linear, tools are NOT shown in catalog, while AllToolNames lists them for Muse Code.
	var cat ExtensionCatalog
	if err := c.Post(context.Background(), "extensions/catalog", map[string]any{"audience": "agents"}, &cat); err != nil {
		t.Fatalf("catalog before connect: %v", err)
	}
	if len(cat.Tools) != 0 {
		t.Fatalf("expected 0 connected tools before connect, got %+v", cat.Tools)
	}
	if len(cat.AllToolNames) < 7 {
		t.Fatalf("expected all 7 linear_* tool names in AllToolNames, got %v", cat.AllToolNames)
	}

	// 2. Owner-click-bound 10-min OAuth Connect via console (/v1/linear/oauth -> HandOff -> FinishConnect).
	if code, _ := clickConnect(t, b, "lab", "linear"); code != http.StatusForbidden {
		t.Fatalf("member clicking Connect: %d, want 403", code)
	}
	code, at := clickConnect(t, a, "lab", "linear")
	if code != http.StatusOK || at.Host != "linear.app" || at.Query().Get("redirect_uri") != callback {
		t.Fatalf("Connect = %d %s", code, at)
	}
	approved := url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}
	if end := providerReturns(t, b, callback, approved); end.Fragment != "connections/linear=expired" {
		t.Fatalf("Bob opening Ada's OAuth link: %s, want expired", end)
	}
	if end := providerReturns(t, a, callback, approved); end.String() != console+"/?org=lab#connections/linear=connected" {
		t.Fatalf("Ada back from Linear: %s", end)
	}
	if end := providerReturns(t, a, callback, approved); end.Fragment != "connections/linear=expired" {
		t.Fatalf("replayed OAuth callback: %s, want expired", end)
	}

	// 3. Connected! Catalog now exposes all 7 linear_* tools + linear: send target.
	cat = ExtensionCatalog{}
	if err := c.Post(context.Background(), "extensions/catalog", map[string]any{"audience": "agents"}, &cat); err != nil {
		t.Fatalf("catalog after connect: %v", err)
	}
	if len(cat.Tools) != 7 || len(cat.SendTargets) != 1 || cat.SendTargets[0].Name != "linear" {
		t.Fatalf("catalog after connect = %d tools, %+v send targets", len(cat.Tools), cat.SendTargets)
	}

	// 4. Send + extension tool call + Funnel PublicHandler webhook delivery via HTTP Host API.
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	var toolOut struct{ Text string }
	if err := c.Post(context.Background(), "extensions/tools/linear_issues/call", map[string]any{"args": map[string]any{"team": "ENG"}}, &toolOut); err != nil {
		t.Fatalf("call linear_issues: %v", err)
	}
	if !strings.Contains(toolOut.Text, "ENG-1") {
		t.Fatalf("linear_issues output = %q", toolOut.Text)
	}

	public := httptest.NewServer(s.PublicHandler())
	t.Cleanup(public.Close)
	internet := &org{t: t, server: s, srv: public}

	// OAuth callback is NOT exposed on Funnel PublicHandler.
	oauthResp, err := http.Get(public.URL + "/v1/linear/oauth?code=c1&state=s")
	if err != nil {
		t.Fatal(err)
	}
	oauthResp.Body.Close()
	if oauthResp.StatusCode != http.StatusNotFound {
		t.Fatalf("Funnel /v1/linear/oauth status = %d, want 404", oauthResp.StatusCode)
	}
	// Bad webhook signature is rejected on Funnel.
	if code := internet.comment(t, "wrong-secret", "c-bad", "nope"); code != http.StatusUnauthorized {
		t.Fatalf("bad signature webhook status = %d, want 401", code)
	}
	// Valid signed webhook on Funnel /v1/linear/events delivers reply back to laptop agent via /v1/ext-host/deliver!
	if code := internet.comment(t, "app-hook", "c-9", "us-east-1, please"); code != http.StatusOK {
		t.Fatalf("valid webhook status = %d, want 200", code)
	}
	waitFor(t, "reply delivered via standalone Linear -> Host API", func() bool { return laptop.sentCount() == 1 })
	laptop.mu.Lock()
	gotText := laptop.sent[0].Text
	laptop.mu.Unlock()
	if !strings.Contains(gotText, "us-east-1, please") {
		t.Fatalf("agent got %q", gotText)
	}

	// 5. Approval-gated declarative uninstall command (through /v1/ext-host/approvals/check).
	var gotApproval pool.Approval
	approvedDone := make(chan struct{})
	c.AskOwner = func(_ string, ap pool.Approval) {
		gotApproval = ap
		go func() {
			defer close(approvedDone)
			if code := a.call("POST", "approval", true, map[string]any{"code": ap.Code, "approve": true}, nil); code != http.StatusNoContent {
				t.Errorf("owner approving uninstall: %d", code)
			}
		}()
	}
	var cmdResp extensions.CommandResponse
	if err := c.Post(context.Background(), "extensions/linear/command", map[string]any{"command": []string{"uninstall"}}, &cmdResp); err != nil {
		t.Fatalf("approval-gated uninstall command: %v", err)
	}
	<-approvedDone
	if gotApproval.Code == "" || !cmdResp.Done {
		t.Fatalf("approval=%+v cmdResp=%+v", gotApproval, cmdResp)
	}

	// Tools disappear again after disconnect.
	cat = ExtensionCatalog{}
	if err := c.Post(context.Background(), "extensions/catalog", map[string]any{"audience": "agents"}, &cat); err != nil {
		t.Fatalf("catalog after disconnect: %v", err)
	}
	if len(cat.Tools) != 0 {
		t.Fatalf("expected 0 connected tools after uninstall, got %+v", cat.Tools)
	}
}

func TestStandaloneLinearHandoverFromCoreDBEndToEnd(t *testing.T) {
	fl := &fakeLinear{}
	linAPI := httptest.NewServer(fl)
	t.Cleanup(linAPI.Close)

	dir := t.TempDir()
	coreDBPath := filepath.Join(dir, "orgs.db")
	coreKey := "old-core-token-key"

	// Phase 1: Org "acme" connects Linear on the old bundled in-process server and sends a comment.
	store1, err := OpenStore(coreDBPath)
	if err != nil {
		t.Fatal(err)
	}
	store1.SetSealKey(coreKey)
	token, err := store1.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	s1 := New(store1, "admin", nil)
	s1.Extensions = append(s1.Extensions, &linear.Ext{API: linAPI.URL})
	mux1 := http.NewServeMux()
	s1.Register(mux1)
	srv1 := httptest.NewServer(mux1)
	s1.PublicURL = srv1.URL

	o1 := &org{t: t, server: s1, srv: srv1, token: token}
	laptop1 := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c1 := o1.join(laptop1)
	waitFor(t, "laptop1 agents", func() bool { return len(s1.agents("acme")) == 1 })
	if err := c1.Post(context.Background(), "linear/install", map[string]string{"key": "lin_api_existing"}, nil); err != nil {
		t.Fatalf("bundled linear install: %v", err)
	}
	if _, err := c1.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "Before handover", Agent: "cc-00000001"}); err != nil {
		t.Fatalf("bundled send: %v", err)
	}
	fl.mu.Lock()
	existingWebhookSecret := fl.secret
	fl.mu.Unlock()
	for _, cancel := range o1.cancel {
		cancel()
	}
	srv1.Close()
	store1.Close()

	// Phase 2: Hand over Linear state from core DB into standalone Linear's own DB under a new sealing key.
	linDB, err := db.Open(filepath.Join(dir, "linear.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = linDB.Close() })
	linStore, err := linear.OpenStore(linDB, "new-standalone-linear-key")
	if err != nil {
		t.Fatal(err)
	}
	coreRawDB, err := db.Open(coreDBPath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := linStore.TakeOverAll(context.Background(), coreRawDB, coreKey, true)
	_ = coreRawDB.Close()
	if err != nil || len(res.Imported) != 1 || res.Imported[0] != "acme" || len(res.Purged) != 1 {
		t.Fatalf("TakeOverAll = %+v, %v", res, err)
	}

	// Phase 3: Start a new orgserver with standalone remote Linear (NO bundled Linear!) and NO reconnect.
	extSecret := "standalone-ext-secret"
	hostSecret := "standalone-host-secret"
	hostClient := &linear.HTTPHostClient{HostSecret: hostSecret}
	linExt := &linear.Ext{
		API:     linAPI.URL,
		Store:   linStore,
		HostAPI: hostClient,
	}
	linSrv := httptest.NewServer(linExt.NewHTTPHandler(linear.HTTPConfig{Secret: extSecret}))
	t.Cleanup(linSrv.Close)

	store2, err := OpenStore(coreDBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store2.Close() })
	store2.SetSealKey(coreKey)
	s2 := New(store2, "admin", nil)
	s2.ExtSecret = hostSecret
	m, err := extensions.FetchManifest(context.Background(), linSrv.Client(), linSrv.URL, extSecret)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.RegisterRemoteExtension(linSrv.URL, extSecret, m, m.Needs); err != nil {
		t.Fatal(err)
	}
	mux2 := http.NewServeMux()
	s2.Register(mux2)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	s2.PublicURL = srv2.URL
	s2.Loopback = srv2.URL
	linExt.PublicURL = srv2.URL
	hostClient.BaseURL = srv2.URL
	hostClient.Client = srv2.Client()

	// Reconnect existing machine credential to the restarted org server.
	laptop2 := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	m2 := c1.Membership
	m2.Server = srv2.URL
	o2 := &org{t: t, server: s2, srv: srv2}
	// Open presence socket with existing machine credential.
	ctx2, cancel2 := context.WithCancel(context.Background())
	t.Cleanup(cancel2)
	go pool.Daemon{Membership: m2, Local: laptop2, ScanEvery: 20 * time.Millisecond}.Run(ctx2)
	waitFor(t, "laptop2 reconnected", func() bool { return len(s2.agents("acme")) == 1 })
	c2 := pool.Client{Membership: m2}

	// Without any reconnect, acme already has Linear tools, can Send, and receives webhook replies on its handed-over route!
	var cat ExtensionCatalog
	if err := c2.Post(context.Background(), "extensions/catalog", map[string]any{"audience": "agents"}, &cat); err != nil {
		t.Fatalf("catalog after handover: %v", err)
	}
	if len(cat.Tools) != 7 {
		t.Fatalf("expected 7 linear tools immediately after handover, got %d", len(cat.Tools))
	}
	if _, err := c2.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "After handover", Agent: "cc-00000001"}); err != nil {
		t.Fatalf("Send after handover without reconnect: %v", err)
	}

	public2 := httptest.NewServer(s2.PublicHandler())
	t.Cleanup(public2.Close)
	o2.srv = public2
	rawBody, _ := json.Marshal(map[string]any{
		"action": "create", "type": "Comment", "organizationId": "lin-org",
		"webhookTimestamp": time.Now().UnixMilli(),
		"actor":            map[string]any{"name": "Sam"},
		"data":             map[string]any{"id": "c-after-handover", "body": "Ship it!", "issueId": "issue-uuid"},
	})
	req, _ := http.NewRequest("POST", public2.URL+"/v1/linear/events", bytes.NewReader(rawBody))
	for k, v := range linear.Sign(existingWebhookSecret, rawBody) {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("handed-over webhook status = %d, want 200", resp.StatusCode)
	}
	waitFor(t, "handed-over reply delivered to agent", func() bool { return laptop2.sentCount() == 1 })
	laptop2.mu.Lock()
	reply := laptop2.sent[0].Text
	laptop2.mu.Unlock()
	if !strings.Contains(reply, "Ship it!") {
		t.Fatalf("unexpected handed-over reply: %q", reply)
	}
}
