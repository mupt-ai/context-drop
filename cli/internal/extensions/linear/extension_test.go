package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// fakeLinearAPI simulates Linear's GraphQL and OAuth token endpoints for unit and protocol tests.
type fakeLinearAPI struct {
	mu       sync.Mutex
	orgID    string
	orgName  string
	comments []string
	secret   string
	deleted  []string
	auth     []string
	grants   []string
	vars     []map[string]any
}

func newFakeLinearAPI(t *testing.T) (*fakeLinearAPI, *httptest.Server) {
	t.Helper()
	f := &fakeLinearAPI{orgID: "lin-org-1", orgName: "Acme"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeLinearAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/oauth/token" {
		_ = r.ParseForm()
		f.mu.Lock()
		f.grants = append(f.grants, r.PostForm.Get("grant_type"))
		n := len(f.grants)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "tok-" + string(rune('0'+n)),
			"refresh_token": "ref-" + string(rune('0'+n)),
			"expires_in":    86399,
		})
		return
	}
	var in struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.vars = append(f.vars, in.Variables)
	orgID, orgName := f.orgID, f.orgName
	f.mu.Unlock()

	issueObj := func(ident string) map[string]any {
		return map[string]any{
			"id": "issue-uuid", "identifier": ident, "title": "Flaky deploy",
			"url":           "https://linear.app/acme/issue/" + ident,
			"state":         map[string]any{"name": "Todo"},
			"team":          map[string]any{"id": "team-1", "key": "ENG"},
			"priorityLabel": "High",
		}
	}

	var data any
	switch q := in.Query; {
	case strings.Contains(q, "viewer"):
		data = map[string]any{
			"viewer":       map[string]any{"id": "u-bot", "name": "Ops Bot"},
			"organization": map[string]any{"id": orgID, "name": orgName},
		}
	case strings.Contains(q, "webhookCreate"):
		input := in.Variables["input"].(map[string]any)
		f.mu.Lock()
		f.secret = input["secret"].(string)
		f.mu.Unlock()
		data = map[string]any{"webhookCreate": map[string]any{"success": true, "webhook": map[string]any{"id": "hook-1"}}}
	case strings.Contains(q, "webhookDelete"):
		f.mu.Lock()
		f.deleted = append(f.deleted, in.Variables["id"].(string))
		f.mu.Unlock()
		data = map[string]any{"webhookDelete": map[string]any{"success": true}}
	case strings.Contains(q, "commentCreate"):
		input := in.Variables["input"].(map[string]any)
		f.mu.Lock()
		f.comments = append(f.comments, input["body"].(string))
		n := len(f.comments)
		f.mu.Unlock()
		data = map[string]any{"commentCreate": map[string]any{"success": true, "comment": map[string]any{"id": "c-" + string(rune('0'+n)), "url": "https://linear.app/x"}}}
	case strings.Contains(q, "comments(last:"):
		data = map[string]any{"issue": map[string]any{"comments": map[string]any{"nodes": []any{
			map[string]any{"id": "c-0", "body": "Initial note", "createdAt": time.Now().UTC().Format(time.RFC3339), "user": map[string]any{"displayName": "Sam"}},
		}}}}
	case strings.Contains(q, "issueCreate"), strings.Contains(q, "issueUpdate"):
		data = map[string]any{"issueCreate": map[string]any{"issue": issueObj("ENG-2")}, "issueUpdate": map[string]any{"issue": issueObj("ENG-1")}}
	case strings.Contains(q, "workflowStates"):
		data = map[string]any{"workflowStates": map[string]any{"nodes": []any{map[string]any{"id": "st-1", "name": "In Progress"}}}}
	case strings.Contains(q, "issues("):
		data = map[string]any{"issues": map[string]any{"nodes": []any{issueObj("ENG-1")}}}
	case strings.Contains(q, "teams"):
		data = map[string]any{"teams": map[string]any{"nodes": []any{map[string]any{"id": "team-1", "key": "ENG", "name": "Engineering", "states": map[string]any{"nodes": []any{map[string]any{"name": "Todo"}}}}}}}
	case strings.Contains(q, "issue("):
		data = map[string]any{"issue": issueObj("ENG-1")}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// fakeHostServer simulates the core org server's Extension Host API (/v1/ext-host/*).
type fakeHostServer struct {
	secret string

	mu              sync.Mutex
	deliveries      []hostDelivery
	approvalGate    bool
	approvedHeader  string
	approvalActions []string
}

type hostDelivery struct {
	Org, Agent, Text, From string
}

func newFakeHostServer(t *testing.T, secret string) (*fakeHostServer, *httptest.Server) {
	t.Helper()
	h := &fakeHostServer{secret: secret}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv
}

func (h *fakeHostServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	grant, ok := extensions.VerifyHostGrant(h.secret, tok, time.Now())
	if !ok {
		extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad host token")
		return
	}
	switch r.URL.Path {
	case "/v1/ext-host/deliver":
		if !grant.HasNeed(extensions.NeedDeliver) {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", "missing deliver need")
			return
		}
		var in struct {
			Org, Agent, Text, From string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		h.mu.Lock()
		h.deliveries = append(h.deliveries, hostDelivery{Org: in.Org, Agent: in.Agent, Text: in.Text, From: in.From})
		h.mu.Unlock()
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"delivered": true})
	case "/v1/ext-host/approvals/check":
		if !grant.HasNeed(extensions.NeedApprovals) {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", "missing approvals need")
			return
		}
		var in struct {
			Org, Machine, Action, What string
			ApprovalHeader             string `json:"approval_header"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		h.mu.Lock()
		h.approvalActions = append(h.approvalActions, in.Action)
		gated := h.approvalGate
		wantHdr := h.approvedHeader
		h.mu.Unlock()
		if gated && (wantHdr == "" || in.ApprovalHeader != wantHdr) {
			extensions.WriteJSON(w, http.StatusForbidden, map[string]*pool.Error{
				"error": {
					Code:    "approval_required",
					Message: in.Action + " needs owner approval",
					Approval: &pool.Approval{
						Code: "ABCD-EFGH",
						URL:  "https://console.example/approve?code=ABCD-EFGH",
						Poll: "cda_poll_1",
					},
				},
			})
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"approved": true})
	default:
		http.NotFound(w, r)
	}
}

func (h *fakeHostServer) deliveryCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.deliveries)
}

func openTestStore(t *testing.T, key string) *Store {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "linear.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	st, err := OpenStore(d, key)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestStandaloneRemoteProtocolToolsWebhooksAndConnect(t *testing.T) {
	fl, linSrv := newFakeLinearAPI(t)
	hostSecret := "core-host-secret"
	extSecret := "ext-hmac-secret"
	fh, hostSrv := newFakeHostServer(t, hostSecret)

	store := openTestStore(t, "linear-own-seal-key")
	ext := &Ext{
		ClientID:      "lin-cid",
		ClientSecret:  "lin-cs",
		WebhookSecret: "lin-app-hook",
		API:           linSrv.URL,
		TokenURL:      linSrv.URL + "/oauth/token",
		PublicURL:     "https://core.example",
		Store:         store,
		HostAPI: &HTTPHostClient{
			BaseURL:    hostSrv.URL,
			HostSecret: hostSecret,
			Client:     hostSrv.Client(),
		},
	}

	extSrv := httptest.NewServer(ext.NewHTTPHandler(HTTPConfig{Secret: extSecret}))
	defer extSrv.Close()

	// Unsigned call to /send must be rejected.
	resp, err := http.Post(extSrv.URL+"/send", "application/json", strings.NewReader(`{"org":"acme"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned /send status = %d, want 401", resp.StatusCode)
	}

	// Fetch and validate manifest over HTTP, then register in Registry as a RemoteBinding.
	m, err := extensions.FetchManifest(context.Background(), extSrv.Client(), extSrv.URL, extSecret)
	if err != nil {
		t.Fatalf("FetchManifest: %v", err)
	}
	if !m.MatchesTarget("linear:ENG-123") || m.MatchesTarget("#general") {
		t.Fatalf("unexpected target matching for %+v", m.Targets)
	}
	if !slices.Contains(m.Needs, extensions.NeedDeliver) || !slices.Contains(m.Needs, extensions.NeedApprovals) {
		t.Fatalf("manifest needs = %v, want deliver + approvals", m.Needs)
	}
	var pubEvents, privOAuth bool
	for _, wh := range m.Webhooks {
		if wh.Path == "/events" && wh.Public {
			pubEvents = true
		}
		if wh.Path == "/oauth" && !wh.Public {
			privOAuth = true
		}
	}
	if !pubEvents || !privOAuth {
		t.Fatalf("webhooks = %+v, want public /events and non-public /oauth", m.Webhooks)
	}

	rb := extensions.NewRemoteBinding(extensions.RemoteConfig{
		URL:           extSrv.URL,
		Manifest:      m,
		Secret:        extSecret,
		ApprovedNeeds: m.Needs,
		HostURL:       func() string { return hostSrv.URL },
		MintHostToken: func(org string) (string, error) {
			return extensions.SignHostGrant(hostSecret, extensions.HostGrant{
				Org:       org,
				Extension: Name,
				Needs:     m.Needs,
				Exp:       time.Now().Add(5 * time.Minute).Unix(),
			})
		},
		Client: extSrv.Client(),
	})

	reg := extensions.NewRegistry()
	if err := reg.Register("acme", rb); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if got := reg.Tools("acme", extensions.AudienceAgents); len(got) != 7 {
		t.Fatalf("agent tools = %d, want 7", len(got))
	}
	if got := reg.Tools("acme", extensions.AudiencePersistent); len(got) != 2 {
		t.Fatalf("persistent tools = %d, want 2", len(got))
	}

	ctx := context.Background()
	// Before connect, summary reports disconnected and connect=true (OAuth configured).
	sum, ok := rb.Summary(ctx, "acme")
	if !ok || sum.Connected || !sum.Connect {
		t.Fatalf("summary before connect = %+v, %v", sum, ok)
	}

	// Owner-initiated console Connect flow through RemoteBinding.
	link, ok := rb.ConnectURL(ctx, "acme", "cdc_owner_state")
	if !ok {
		t.Fatal("ConnectURL returned ok=false")
	}
	u, _ := url.Parse(link)
	if u.Host != "linear.app" || u.Query().Get("redirect_uri") != "https://core.example/v1/linear/oauth" || u.Query().Get("state") != "cdc_owner_state" {
		t.Fatalf("ConnectURL = %s", link)
	}
	if err := rb.FinishConnect(httptest.NewRequest("GET", "/?code=c1", nil), "acme", "Ada", "c1", "cdc_owner_state"); err != nil {
		t.Fatalf("FinishConnect: %v", err)
	}

	// Second org connecting the same Linear workspace fails with ErrTaken.
	if err := rb.FinishConnect(httptest.NewRequest("GET", "/?code=c2", nil), "beta", "Bob", "c2", "cdc_beta"); !errors.Is(err, extensions.ErrTaken) {
		t.Fatalf("second org FinishConnect err = %v, want ErrTaken", err)
	}

	sum, ok = rb.Summary(ctx, "acme")
	if !ok || !sum.Connected || sum.By != "Ada" || !strings.Contains(sum.Detail, "Acme") {
		t.Fatalf("summary after connect = %+v, %v", sum, ok)
	}

	// Exercise agent tools + persistent tools through RemoteBinding.CallTool.
	caller := extensions.NewCaller("acme", "laptop", "", nil)
	for _, tc := range []struct {
		tool string
		args string
		want string
	}{
		{"linear_issues", `{"team":"ENG"}`, "ENG-1"},
		{"linear_issue", `{"id":"ENG-1"}`, "Flaky deploy"},
		{"linear_create_issue", `{"team":"ENG","title":"New bug"}`, "ENG-2"},
		{"linear_update_issue", `{"id":"ENG-1","state":"In Progress"}`, "ENG-1"},
		{"linear_teams", `{}`, "Engineering"},
		{"linear_read", `{"target":"linear:ENG-1"}`, "Initial note"},
		{"linear_api", `{"query":"query { teams { nodes { key } } }"}`, "ENG"},
		{"read_linear", `{"issue":"ENG-1"}`, "Initial note"},
	} {
		out, err := rb.CallTool(ctx, caller, tc.tool, json.RawMessage(tc.args))
		if err != nil || !strings.Contains(out, tc.want) {
			t.Fatalf("CallTool(%s) = %q, %v (want substring %q)", tc.tool, out, err, tc.want)
		}
	}

	// linear_api refuses commentCreate so comments go through send/message_linear.
	if _, err := rb.CallTool(ctx, caller, "linear_api", json.RawMessage(`{"query":"mutation { commentCreate(input:{}) { success } }"}`)); err == nil || !strings.Contains(err.Error(), "send linear:") {
		t.Fatalf("linear_api commentCreate err = %v", err)
	}

	// Persistent tool message_linear posts comment and sets up route for replies.
	out, err := rb.CallTool(ctx, caller, "message_linear", json.RawMessage(`{"issue":"ENG-1","text":"Working on it","reply_to":"agent-ops/pi-1"}`))
	if err != nil || out != "sent to linear:ENG-1" {
		t.Fatalf("CallTool(message_linear) = %q, %v", out, err)
	}

	// Send also records route for coding agent.
	sendRes, perr := rb.Send(ctx, caller, "linear:ENG-1", "Which region?", "laptop", "laptop/cc-1")
	if perr != nil || sendRes.ID != "linear:ENG-1" || !sendRes.Delivered {
		t.Fatalf("Send = %+v, %v", sendRes, perr)
	}

	// Webhook with bad signature is rejected with 401 and delivers nothing.
	badBody, _ := json.Marshal(map[string]any{
		"action": "create", "type": "Comment", "organizationId": fl.orgID,
		"webhookTimestamp": time.Now().UnixMilli(),
		"actor":            map[string]any{"name": "Sam"},
		"data":             map[string]any{"id": "c-bad", "body": "hi", "issueId": "issue-uuid"},
	})
	badReq := httptest.NewRequest("POST", "/v1/linear/events", bytes.NewReader(badBody))
	badReq.Header = Sign("wrong-secret", badBody)
	badRec := httptest.NewRecorder()
	rb.ForwardWebhook(badRec, badReq, "", "/events")
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad webhook status = %d, want 401", badRec.Code)
	}

	// Valid signed webhook delivers to BOTH routed agents via HTTP Host API (/v1/ext-host/deliver).
	goodBody, _ := json.Marshal(map[string]any{
		"action": "create", "type": "Comment", "organizationId": fl.orgID,
		"webhookTimestamp": time.Now().UnixMilli(),
		"actor":            map[string]any{"name": "Sam"},
		"data":             map[string]any{"id": "c-good", "body": "us-east-1 please", "issueId": "issue-uuid"},
	})
	goodReq := httptest.NewRequest("POST", "/v1/linear/events", bytes.NewReader(goodBody))
	goodReq.Header = Sign("lin-app-hook", goodBody)
	goodRec := httptest.NewRecorder()
	rb.ForwardWebhook(goodRec, goodReq, "", "/events")
	if goodRec.Code != http.StatusOK {
		t.Fatalf("good webhook status = %d, want 200", goodRec.Code)
	}
	waitUntil(t, "deliveries via HTTP Host API", func() bool { return fh.deliveryCount() == 2 })
	fh.mu.Lock()
	var agents []string
	for _, d := range fh.deliveries {
		agents = append(agents, d.Agent)
		if d.Org != "acme" || !strings.Contains(d.Text, "us-east-1 please") || d.From != "Sam on Linear" {
			t.Errorf("unexpected delivery %+v", d)
		}
	}
	fh.mu.Unlock()
	if !slices.Contains(agents, "agent-ops/pi-1") || !slices.Contains(agents, "laptop/cc-1") {
		t.Fatalf("delivered agents = %v", agents)
	}

	// Disconnect clears org state and releases workspace claim.
	was, err := rb.Disconnect(ctx, "acme")
	if err != nil || !was {
		t.Fatalf("Disconnect = %v, %v", was, err)
	}
	sum, _ = rb.Summary(ctx, "acme")
	if sum.Connected {
		t.Fatal("still connected after Disconnect")
	}
}

func TestDeclarativeCommandsOAuthFormAndApprovals(t *testing.T) {
	fl, linSrv := newFakeLinearAPI(t)
	hostSecret := "host-sec"
	extSecret := "ext-sec"
	fh, hostSrv := newFakeHostServer(t, hostSecret)
	fh.approvalGate = true
	fh.approvedHeader = "cda_approved_ok"

	ctx := context.Background()
	caller := extensions.NewCaller("acme", "laptop", "", nil)

	// 1. OAuth mode: approval-gated install -> open_and_wait -> /webhook/oauth -> poll done -> read/api -> uninstall.
	oauthExt := &Ext{
		ClientID:      "lin-cid",
		ClientSecret:  "lin-cs",
		WebhookSecret: "app-hook",
		API:           linSrv.URL,
		TokenURL:      linSrv.URL + "/oauth/token",
		PublicURL:     "https://core.example",
		Store:         openTestStore(t, "seal-oauth"),
		HostAPI:       &HTTPHostClient{BaseURL: hostSrv.URL, HostSecret: hostSecret, Client: hostSrv.Client()},
	}
	oauthSrv := httptest.NewServer(oauthExt.NewHTTPHandler(HTTPConfig{Secret: extSecret}))
	defer oauthSrv.Close()
	rb := extensions.NewRemoteBinding(extensions.RemoteConfig{
		URL:      oauthSrv.URL,
		Manifest: oauthExt.Manifest(),
		Secret:   extSecret,
		HostURL:  func() string { return hostSrv.URL },
		MintHostToken: func(org string) (string, error) {
			return extensions.SignHostGrant(hostSecret, extensions.HostGrant{
				Org: org, Extension: Name, Needs: oauthExt.Manifest().Needs, Exp: time.Now().Add(5 * time.Minute).Unix(),
			})
		},
		Client: oauthSrv.Client(),
	})

	// Unapproved install is refused with approval_required.
	if _, err := rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"install"}}); err == nil || !strings.Contains(err.Error(), "owner approval") {
		t.Fatalf("unapproved install err = %v, want owner approval error", err)
	}

	// Approved install returns StepOpenAndWait with Linear authorize link and continuation.
	fh.approvalGate = false
	res, err := rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"install"}})
	if err != nil || res.Done || len(res.Steps) != 1 || res.Steps[0].Kind != extensions.StepOpenAndWait {
		t.Fatalf("oauth install step = %+v, %v", res, err)
	}
	step := res.Steps[0]
	if step.TimeoutSec != int(oauthStateTTL.Seconds()) || !step.Open || step.Continuation == "" {
		t.Fatalf("unexpected open_and_wait step: %+v", step)
	}
	// Poll before callback completes: still not done.
	pollRes, err := rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"install"}, Continuation: step.Continuation, Poll: true})
	if err != nil || pollRes.Done {
		t.Fatalf("poll before callback = %+v, %v", pollRes, err)
	}

	// Complete callback via ForwardWebhook /oauth with the signed state from the authorize URL.
	u, _ := url.Parse(step.URL)
	state := u.Query().Get("state")
	// Tampered state is refused.
	badCB := httptest.NewRecorder()
	rb.ForwardWebhook(badCB, httptest.NewRequest("GET", "/v1/linear/oauth?code=c1&state=tampered"+url.QueryEscape(state), nil), "", "/oauth")
	if badCB.Code != http.StatusBadRequest {
		t.Fatalf("tampered oauth state status = %d, want 400", badCB.Code)
	}
	// Valid state connects the org.
	goodCB := httptest.NewRecorder()
	rb.ForwardWebhook(goodCB, httptest.NewRequest("GET", "/v1/linear/oauth?code=c1&state="+url.QueryEscape(state), nil), "", "/oauth")
	if goodCB.Code != http.StatusOK || !strings.Contains(goodCB.Body.String(), "Linear connected") {
		t.Fatalf("oauth callback = %d %s", goodCB.Code, goodCB.Body.String())
	}

	// Poll after callback: done!
	pollRes, err = rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"install"}, Continuation: step.Continuation, Poll: true})
	if err != nil || !pollRes.Done || !strings.Contains(pollRes.Steps[0].Text, "Acme") {
		t.Fatalf("poll after callback = %+v, %v", pollRes, err)
	}

	// Declarative read + api + status commands.
	readRes, err := rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"read"}, Args: []string{"ENG-1"}})
	if err != nil || !readRes.Done || !strings.Contains(readRes.Steps[0].Text, "Initial note") {
		t.Fatalf("read command = %+v, %v", readRes, err)
	}
	apiRes, err := rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"api"}, Args: []string{"query { teams { nodes { key } } }"}})
	if err != nil || !apiRes.Done || !strings.Contains(string(apiRes.Steps[0].JSON), "ENG") {
		t.Fatalf("api command = %+v, %v", apiRes, err)
	}
	statusRes, err := rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"status"}})
	if err != nil || !strings.Contains(statusRes.Steps[0].Text, "Acme") {
		t.Fatalf("status command = %+v, %v", statusRes, err)
	}

	// Approval-gated uninstall refuses when gate is on, succeeds when approved.
	fh.approvalGate = true
	if _, err := rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"uninstall"}}); err == nil {
		t.Fatal("unapproved uninstall succeeded")
	}
	fh.approvalGate = false
	unRes, err := rb.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"uninstall"}})
	if err != nil || !unRes.Done || !strings.Contains(unRes.Steps[0].Text, "disconnected") {
		t.Fatalf("uninstall command = %+v, %v", unRes, err)
	}

	// 2. API-key fallback mode (no ClientID): install returns StepForm, then FormValues["key"] connects.
	apiKeyExt := &Ext{
		API:       linSrv.URL,
		PublicURL: "https://core.example",
		Store:     openTestStore(t, "seal-apikey"),
		HostAPI:   &HTTPHostClient{BaseURL: hostSrv.URL, HostSecret: hostSecret, Client: hostSrv.Client()},
	}
	formRes, err := apiKeyExt.HandleCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"install"}})
	if err != nil || formRes.Done || len(formRes.Steps) != 1 || formRes.Steps[0].Kind != extensions.StepForm {
		t.Fatalf("api-key fallback form = %+v, %v", formRes, err)
	}
	if len(formRes.Steps[0].Fields) != 1 || formRes.Steps[0].Fields[0].Name != "key" || !formRes.Steps[0].Fields[0].Secret {
		t.Fatalf("form fields = %+v", formRes.Steps[0].Fields)
	}
	doneRes, err := apiKeyExt.HandleCommand(ctx, extensions.CommandRequest{
		Org:        "acme",
		Caller:     caller,
		Command:    []string{"install"},
		FormValues: map[string]string{"key": "lin_api_secret"},
	})
	if err != nil || !doneRes.Done || !strings.Contains(doneRes.Steps[0].Text, "Acme") {
		t.Fatalf("api-key form submit = %+v, %v", doneRes, err)
	}
	// Uninstall deletes the API-key webhook.
	if _, err := apiKeyExt.HandleCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: []string{"uninstall"}}); err != nil {
		t.Fatalf("api-key uninstall: %v", err)
	}
	fl.mu.Lock()
	deleted := slices.Clone(fl.deleted)
	fl.mu.Unlock()
	if !slices.Contains(deleted, "hook-1") {
		t.Fatalf("expected webhook hook-1 deleted on uninstall, got %v", deleted)
	}
}

func TestBackgroundDailyTokenRefreshAndRoutePruning(t *testing.T) {
	fl, linSrv := newFakeLinearAPI(t)
	store := openTestStore(t, "seal-bg")
	ext := &Ext{
		ClientID:        "lin-cid",
		ClientSecret:    "lin-cs",
		WebhookSecret:   "app-hook",
		API:             linSrv.URL,
		TokenURL:        linSrv.URL + "/oauth/token",
		PublicURL:       "https://core.example",
		Store:           store,
		RefreshInterval: 20 * time.Millisecond,
		RefreshWindow:   2 * time.Hour,
	}
	ctx := context.Background()
	if err := ext.FinishConnect(httptest.NewRequest("GET", "/?code=c1", nil), "acme", "Ada", "c1"); err != nil {
		t.Fatal(err)
	}
	// Push token expiry inside the 2-hour proactive refresh window and seed one active + one expired (>30d) route.
	if err := store.Update(ctx, "acme", func(st *state) error {
		st.Installs[0].Expires = time.Now().Add(30 * time.Minute)
		st.Routes = []Route{
			{Org: "acme", IssueID: "issue-old", Identifier: "ENG-OLD", Agents: []string{"laptop/cc-old"}, At: time.Now().Add(-31 * 24 * time.Hour)},
			{Org: "acme", IssueID: "issue-new", Identifier: "ENG-NEW", Agents: []string{"laptop/cc-new"}, At: time.Now().Add(-time.Hour)},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		ext.Run(runCtx)
		close(done)
	}()

	waitUntil(t, "background token refresh", func() bool {
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return len(fl.grants) >= 2 && fl.grants[1] == "refresh_token"
	})
	cancel()
	<-done

	// Next Send uses the refreshed token without triggering another refresh, and expired route is gone.
	if _, perr := ext.Send(ctx, extensions.NewCaller("acme", "laptop", "", nil), "linear:ENG-1", "hi", "laptop", ""); perr != nil {
		t.Fatalf("Send after background refresh: %v", perr)
	}
	fl.mu.Lock()
	lastAuth := fl.auth[len(fl.auth)-1]
	fl.mu.Unlock()
	if lastAuth != "Bearer tok-2" {
		t.Fatalf("last auth = %q, want Bearer tok-2", lastAuth)
	}
	if _, ok := ext.routed("acme", "issue-old"); ok {
		t.Fatal("expired >30d route was not pruned")
	}
	if _, ok := ext.routed("acme", "issue-new"); !ok {
		t.Fatal("active route was lost")
	}
}

// memoryCoreHost implements the subset of extensions.Host used by linear.Ext for testing
// live dual-path handover between the legacy core DB and Linear's own Store.
type memoryCoreHost struct {
	extensions.Host
	coreDB *db.DB
	sealer *Sealer
	mu     sync.Mutex
	sent   []hostDelivery
}

func (m *memoryCoreHost) Each(name string, fn func(string, json.RawMessage) error) error {
	rows, err := m.coreDB.Query(`SELECT org, data FROM extension_state WHERE name = ? ORDER BY org`, name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var org, data string
		if err := rows.Scan(&org, &data); err != nil {
			return err
		}
		if err := fn(org, json.RawMessage(data)); err != nil {
			return err
		}
	}
	return rows.Err()
}
func (m *memoryCoreHost) Get(name, org string, v any) (bool, error) {
	var data string
	err := m.coreDB.QueryRow(`SELECT data FROM extension_state WHERE name = ? AND org = ?`, name, org).Scan(&data)
	if db.NoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(data), v)
}
func (m *memoryCoreHost) Update(ctx context.Context, name, org string, v any, fn func() error) error {
	return m.coreDB.InTx(ctx, func(tx *db.Tx) error {
		_, _ = tx.Exec(`INSERT INTO extension_state VALUES (?, ?, '{}') ON CONFLICT (name, org) DO NOTHING`, name, org)
		var data string
		if err := tx.QueryRow(`SELECT data FROM extension_state WHERE name = ? AND org = ?`, name, org).Scan(&data); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(data), v); err != nil {
			return err
		}
		if err := fn(); err != nil {
			return err
		}
		raw, _ := json.Marshal(v)
		_, err := tx.Exec(`UPDATE extension_state SET data = ? WHERE name = ? AND org = ?`, string(raw), name, org)
		return err
	})
}
func (m *memoryCoreHost) Claim(name, key, org string) error {
	_, err := m.coreDB.Exec(`INSERT INTO extension_keys VALUES (?, ?, ?) ON CONFLICT (name, key) DO NOTHING`, name, key, org)
	if err != nil {
		return err
	}
	owner, _, err := m.Owner(name, key)
	if err != nil {
		return err
	}
	if owner != org {
		return extensions.ErrTaken
	}
	return nil
}
func (m *memoryCoreHost) Release(name, key, org string) error {
	_, err := m.coreDB.Exec(`DELETE FROM extension_keys WHERE name = ? AND key = ? AND org = ?`, name, key, org)
	return err
}
func (m *memoryCoreHost) Owner(name, key string) (string, bool, error) {
	var org string
	err := m.coreDB.QueryRow(`SELECT org FROM extension_keys WHERE name = ? AND key = ?`, name, key).Scan(&org)
	if db.NoRows(err) {
		return "", false, nil
	}
	return org, err == nil, err
}
func (m *memoryCoreHost) Once(_, _ string) bool                                          { return true }
func (m *memoryCoreHost) Seal(plain string) (string, error)                              { return m.sealer.Seal(plain) }
func (m *memoryCoreHost) Unseal(sealed string) (string, error)                           { return m.sealer.Unseal(sealed) }
func (m *memoryCoreHost) PublicURL() string                                              { return "https://core.example" }
func (m *memoryCoreHost) Style(string) string                                            { return "" }
func (m *memoryCoreHost) HandOff(http.ResponseWriter, *http.Request) bool                { return false }
func (m *memoryCoreHost) Connection(*http.Request, string, string, string, string, bool) {}
func (m *memoryCoreHost) Deliver(_ context.Context, org, agent, text, from string) *pool.Error {
	m.mu.Lock()
	m.sent = append(m.sent, hostDelivery{Org: org, Agent: agent, Text: text, From: from})
	m.mu.Unlock()
	return nil
}

func TestStateHandoverFromCoreDBWithNoReconnect(t *testing.T) {
	fl, linSrv := newFakeLinearAPI(t)

	// Set up a legacy core DB with extension_state + extension_keys tables (matching orgserver/store.go).
	coreDB, err := db.Open(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer coreDB.Close()
	if err := coreDB.Migrate(`
		CREATE TABLE IF NOT EXISTS extension_state (name TEXT NOT NULL, org TEXT NOT NULL, data TEXT NOT NULL, PRIMARY KEY (name, org));
		CREATE TABLE IF NOT EXISTS extension_keys (name TEXT NOT NULL, key TEXT NOT NULL, org TEXT NOT NULL, PRIMARY KEY (name, key));
	`); err != nil {
		t.Fatal(err)
	}

	legacyKey := "old-core-token-key"
	newKey := "new-linear-extension-key"
	legacySealer := NewSealer(legacyKey)

	// Seed two already-connected orgs in the legacy core DB:
	// - acme: OAuth install + active route + expired (>30d) route
	// - beta: API-key install + webhook secret + active route
	acmeTok, _ := legacySealer.Seal("oauth-access-acme")
	acmeRef, _ := legacySealer.Seal("oauth-refresh-acme")
	betaKey, _ := legacySealer.Seal("lin_api_beta")
	betaSec, _ := legacySealer.Seal("beta-hook-secret")

	seedOrg := func(org string, st state) {
		raw, _ := json.Marshal(st)
		if _, err := coreDB.Exec(`INSERT INTO extension_state VALUES (?, ?, ?)`, Name, org, string(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := coreDB.Exec(`INSERT INTO extension_keys VALUES (?, ?, ?)`, Name, st.Installs[0].LinearOrg, org); err != nil {
			t.Fatal(err)
		}
	}
	seedOrg("acme", state{
		Installs: []Install{{
			Org: "acme", LinearOrg: "lin-acme", Name: "Acme Corp", UserID: "u-1", UserName: "Context Drop",
			TokenSealed: acmeTok, RefreshSealed: acmeRef, Expires: time.Now().Add(12 * time.Hour),
			InstalledBy: "Ada", InstalledAt: time.Now().Add(-24 * time.Hour).UTC(),
		}},
		Routes: []Route{
			{Org: "acme", IssueID: "issue-uuid", Identifier: "ENG-1", Agents: []string{"laptop/cc-acme"}, At: time.Now().Add(-time.Hour).UTC()},
			{Org: "acme", IssueID: "issue-expired", Identifier: "ENG-OLD", Agents: []string{"laptop/cc-old"}, At: time.Now().Add(-35 * 24 * time.Hour).UTC()},
		},
	})
	seedOrg("beta", state{
		Installs: []Install{{
			Org: "beta", LinearOrg: "lin-beta", Name: "Beta Inc", UserID: "u-2", UserName: "Beta Admin",
			KeySealed: betaKey, WebhookID: "wh-beta", SecretSealed: betaSec,
			InstalledBy: "laptop", InstalledAt: time.Now().Add(-48 * time.Hour).UTC(),
		}},
		Routes: []Route{
			{Org: "beta", IssueID: "issue-uuid", Identifier: "BET-9", Agents: []string{"devbox/cc-beta"}, At: time.Now().Add(-2 * time.Hour).UTC()},
		},
	})

	ownStore := openTestStore(t, newKey)
	coreHost := &memoryCoreHost{coreDB: coreDB, sealer: legacySealer}
	ext := &Ext{
		ClientID:      "lin-cid",
		ClientSecret:  "lin-cs",
		WebhookSecret: "app-hook",
		API:           linSrv.URL,
		TokenURL:      linSrv.URL + "/oauth/token",
		Store:         ownStore,
		host:          coreHost,
		ready:         true,
	}

	ctx := context.Background()

	// Safety guard: PurgeCoreOrg refuses to remove beta before beta is in ownStore.
	if err := ownStore.PurgeCoreOrg(ctx, coreDB, "beta"); err == nil {
		t.Fatal("PurgeCoreOrg succeeded for org not yet handed over")
	}

	// Phase 1: Hand over ONLY acme (and purge acme from core DB). Beta stays on the old in-core path!
	imported, err := ownStore.TakeOverOrg(ctx, coreDB, legacyKey, "acme", true)
	if err != nil || !imported {
		t.Fatalf("TakeOverOrg(acme) = %v, %v", imported, err)
	}

	// Verify acme's token was re-sealed under newKey (cannot be unsealed with legacyKey).
	stAcme, found, err := ownStore.Get("acme")
	if err != nil || !found || len(stAcme.Installs) != 1 {
		t.Fatalf("ownStore.Get(acme) = %+v, %v, %v", stAcme, found, err)
	}
	if _, err := legacySealer.Unseal(stAcme.Installs[0].TokenSealed); err == nil {
		t.Fatal("acme token in ownStore still decrypts with legacyKey; expected re-seal with newKey")
	}
	plainTok, err := ownStore.Unseal(stAcme.Installs[0].TokenSealed)
	if err != nil || plainTok != "oauth-access-acme" {
		t.Fatalf("unsealed acme token = %q, %v", plainTok, err)
	}
	// Expired route was dropped; active route was preserved.
	if len(stAcme.Routes) != 1 || stAcme.Routes[0].Identifier != "ENG-1" {
		t.Fatalf("acme handed-over routes = %+v, want only active ENG-1", stAcme.Routes)
	}

	// Both acme (from ownStore) AND beta (still from old core DB!) serve with zero reconnect!
	if _, perr := ext.Send(ctx, extensions.NewCaller("acme", "laptop", "", nil), "linear:ENG-1", "from acme", "laptop", ""); perr != nil {
		t.Fatalf("acme Send after handover: %v", perr)
	}
	if _, perr := ext.Send(ctx, extensions.NewCaller("beta", "devbox", "", nil), "linear:BET-9", "from beta", "devbox", ""); perr != nil {
		t.Fatalf("beta Send while still on core DB: %v", perr)
	}
	fl.mu.Lock()
	auths := slices.Clone(fl.auth)
	fl.mu.Unlock()
	if !slices.Contains(auths, "Bearer oauth-access-acme") || !slices.Contains(auths, "lin_api_beta") {
		t.Fatalf("auth headers = %v, want both acme OAuth and beta API key", auths)
	}

	// Verify acme row is gone from core DB while beta row still exists in core DB.
	var coreAcmeCount, coreBetaCount int
	_ = coreDB.QueryRow(`SELECT count(*) FROM extension_state WHERE name = 'linear' AND org = 'acme'`).Scan(&coreAcmeCount)
	_ = coreDB.QueryRow(`SELECT count(*) FROM extension_state WHERE name = 'linear' AND org = 'beta'`).Scan(&coreBetaCount)
	if coreAcmeCount != 0 || coreBetaCount != 1 {
		t.Fatalf("core DB counts: acme=%d beta=%d, want 0 and 1", coreAcmeCount, coreBetaCount)
	}

	// Idempotency: re-running ImportOrgFromCore for acme returns false, nil.
	if again, err := ownStore.ImportOrgFromCore(ctx, coreDB, legacyKey, "acme"); err != nil || again {
		t.Fatalf("second ImportOrgFromCore(acme) = %v, %v", again, err)
	}

	// Phase 2: Hand over remaining orgs (beta) and switch to standalone mode (host = nil).
	res, err := ownStore.TakeOverAll(ctx, coreDB, legacyKey, true)
	if err != nil {
		t.Fatalf("TakeOverAll: %v", err)
	}
	if !slices.Equal(res.Imported, []string{"beta"}) || !slices.Equal(res.Purged, []string{"beta"}) {
		t.Fatalf("TakeOverAll result = %+v", res)
	}

	// Standalone Ext (host == nil, ownStore only) serves beta's existing webhook with beta's original secret!
	fh, hostSrv := newFakeHostServer(t, "s")
	standaloneExt := &Ext{
		ClientID:      "lin-cid",
		ClientSecret:  "lin-cs",
		WebhookSecret: "app-hook",
		API:           linSrv.URL,
		Store:         ownStore,
		HostAPI:       &HTTPHostClient{BaseURL: hostSrv.URL, HostSecret: "s", Client: hostSrv.Client()},
	}
	whBody, _ := json.Marshal(map[string]any{
		"action": "create", "type": "Comment", "organizationId": "lin-beta",
		"webhookTimestamp": time.Now().UnixMilli(),
		"actor":            map[string]any{"name": "Pat"},
		"data":             map[string]any{"id": "c-beta-reply", "body": "Looks good!", "issueId": "issue-uuid"},
	})
	whReq := httptest.NewRequest("POST", "/v1/linear/events", bytes.NewReader(whBody))
	whReq.Header = Sign("beta-hook-secret", whBody)
	whRec := httptest.NewRecorder()
	standaloneExt.NewHTTPHandler(HTTPConfig{}).ServeHTTP(whRec, whReq)
	if whRec.Code != http.StatusOK {
		body, _ := io.ReadAll(whRec.Body)
		t.Fatalf("standalone beta webhook = %d %s", whRec.Code, body)
	}
	waitUntil(t, "beta reply delivered after handover", func() bool { return fh.deliveryCount() == 1 })
	fh.mu.Lock()
	got := fh.deliveries[0]
	fh.mu.Unlock()
	if got.Org != "beta" || got.Agent != "devbox/cc-beta" || !strings.Contains(got.Text, "Looks good!") {
		t.Fatalf("beta delivery = %+v", got)
	}
}

func TestHandoverPurgeNeverDropsUncopiedState(t *testing.T) {
	coreDB, err := db.Open(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer coreDB.Close()
	if err := coreDB.Migrate(`
		CREATE TABLE IF NOT EXISTS extension_state (name TEXT NOT NULL, org TEXT NOT NULL, data TEXT NOT NULL, PRIMARY KEY (name, org));
		CREATE TABLE IF NOT EXISTS extension_keys (name TEXT NOT NULL, key TEXT NOT NULL, org TEXT NOT NULL, PRIMARY KEY (name, key));
	`); err != nil {
		t.Fatal(err)
	}

	legacyKey := "old-core-token-key"
	newKey := "new-linear-extension-key"
	legacySealer := NewSealer(legacyKey)
	seedCore := func(org, linearOrg, rawTok string) {
		t.Helper()
		sealed, err := legacySealer.Seal(rawTok)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(state{
			Installs: []Install{{Org: org, LinearOrg: linearOrg, TokenSealed: sealed}},
			Routes:   []Route{{Org: org, IssueID: "iss-" + org, Identifier: "ENG-1", Agents: []string{"laptop/cc-1"}, At: time.Now().UTC()}},
		})
		if _, err := coreDB.Exec(`INSERT INTO extension_state VALUES (?, ?, ?)`, Name, org, string(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := coreDB.Exec(`INSERT INTO extension_keys VALUES (?, ?, ?)`, Name, linearOrg, org); err != nil {
			t.Fatal(err)
		}
	}
	coreCount := func(org string) int {
		t.Helper()
		var n int
		if err := coreDB.QueryRow(`SELECT count(*) FROM extension_state WHERE name = ? AND org = ?`, Name, org).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	seedCore("acme", "lin-acme", "tok-acme")
	seedCore("beta", "lin-beta", "tok-beta")
	seedCore("gamma", "lin-gamma", "tok-gamma")

	ownStore := openTestStore(t, newKey)
	ctx := context.Background()

	// Pre-existing non-handed-over row (e.g. empty row created by Store.Update with handed_over_at=0).
	if err := ownStore.Update(ctx, "acme", func(*state) error { return nil }); err != nil {
		t.Fatal(err)
	}

	// PurgeCoreOrg must refuse to delete core rows for an org that was never handed over.
	if err := ownStore.PurgeCoreOrg(ctx, coreDB, "acme"); err == nil {
		t.Fatal("PurgeCoreOrg succeeded for org with non-handed-over row in linear_state")
	}
	if coreCount("acme") != 1 {
		t.Fatal("PurgeCoreOrg deleted core state for non-handed-over org acme")
	}

	// TakeOverOrg with purge=true must not purge core when ImportOrgFromCore skipped the org.
	imported, err := ownStore.TakeOverOrg(ctx, coreDB, legacyKey, "acme", true)
	if err != nil || imported {
		t.Fatalf("TakeOverOrg(acme) = %v, %v; want false, nil", imported, err)
	}
	if coreCount("acme") != 1 {
		t.Fatal("TakeOverOrg purged uncopied core state for acme")
	}

	// Pre-import gamma without purge, then run TakeOverAll with purge=true:
	// - acme (pre-existing, not handed over): skipped, MUST NOT be purged.
	// - gamma (already imported earlier, skipped now): skipped, MUST NOT be purged by TakeOverAll.
	// - beta (newly imported now): imported AND purged.
	if ok, err := ownStore.ImportOrgFromCore(ctx, coreDB, legacyKey, "gamma"); err != nil || !ok {
		t.Fatalf("ImportOrgFromCore(gamma) = %v, %v", ok, err)
	}
	res, err := ownStore.TakeOverAll(ctx, coreDB, legacyKey, true)
	if err != nil {
		t.Fatalf("TakeOverAll: %v", err)
	}
	if !slices.Equal(res.Imported, []string{"beta"}) {
		t.Fatalf("TakeOverAll Imported = %v, want [beta]", res.Imported)
	}
	if !slices.Equal(res.Skipped, []string{"acme", "gamma"}) {
		t.Fatalf("TakeOverAll Skipped = %v, want [acme gamma]", res.Skipped)
	}
	if !slices.Equal(res.Purged, []string{"beta"}) {
		t.Fatalf("TakeOverAll Purged = %v, want [beta]", res.Purged)
	}
	if coreCount("acme") != 1 {
		t.Fatal("TakeOverAll purged uncopied core state for acme")
	}
	if coreCount("gamma") != 1 {
		t.Fatal("TakeOverAll purged skipped org gamma")
	}
	if coreCount("beta") != 0 {
		t.Fatal("TakeOverAll did not purge newly imported org beta")
	}

	// Explicit PurgeCoreOrg still succeeds for gamma because gamma was handed over.
	if err := ownStore.PurgeCoreOrg(ctx, coreDB, "gamma"); err != nil {
		t.Fatalf("PurgeCoreOrg(gamma) failed after verified handover: %v", err)
	}
	if coreCount("gamma") != 0 {
		t.Fatal("PurgeCoreOrg did not remove gamma from core DB")
	}

	// Concurrent ImportOrgFromCore calls on the same org must report imported=true at most once.
	seedCore("raceorg", "lin-race", "tok-race")
	var wg sync.WaitGroup
	var trueCount int
	var mu sync.Mutex
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := ownStore.ImportOrgFromCore(ctx, coreDB, legacyKey, "raceorg")
			if err != nil {
				t.Errorf("concurrent ImportOrgFromCore: %v", err)
				return
			}
			if ok {
				mu.Lock()
				trueCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if trueCount != 1 {
		t.Fatalf("concurrent ImportOrgFromCore reported imported=true %d times, want 1", trueCount)
	}
}

func TestNewHTTPHandlerRejectsUnsignedAndEmptySecret(t *testing.T) {
	ext := &Ext{Store: openTestStore(t, "k")}

	// Empty secret must fail closed on /manifest and all signed routes (while /healthz stays 200).
	hEmpty := ext.NewHTTPHandler(HTTPConfig{})
	rec := httptest.NewRecorder()
	hEmpty.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/manifest", ""},
		{http.MethodPost, "/send", `{"org":"acme"}`},
		{http.MethodPost, "/disconnect", `{"org":"acme"}`},
		{http.MethodPost, "/command", `{"org":"acme","command":["status"]}`},
	} {
		rec := httptest.NewRecorder()
		hEmpty.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("empty secret %s %s = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// Non-empty secret must also reject unsigned /manifest.
	hSigned := ext.NewHTTPHandler(HTTPConfig{Secret: "lin-secret"})
	rec = httptest.NewRecorder()
	hSigned.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/manifest", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned GET /manifest with secret set = %d, want 401", rec.Code)
	}
}
