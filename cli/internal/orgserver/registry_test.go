package orgserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestRemoteExtensionLifecycleAndFunnelAndHostAPI(t *testing.T) {
	o := newOrg(t)
	o.server.Loopback = o.srv.URL
	a := agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")
	a.Name = "Fix Bug"
	laptop := &fakeMachine{
		name:   "laptop",
		agents: []pool.Agent{a},
	}
	c := o.join(laptop)
	waitFor(t, "laptop agents", func() bool { return len(o.server.agents("acme")) == 1 })

	extSecret := "remote-test-secret"
	connected := true
	manifest := extensionapi.Manifest{
		Name:        "pagerduty",
		APIVersion:  extensionapi.ManifestAPIVersion,
		Version:     "1.3.0",
		Title:       "PagerDuty",
		Description: "Page on-call and receive incident updates.",
		Targets: []extensionapi.TargetSpec{
			{Prefix: "pd:", Example: "pd:INC-1", Description: "post a note on a PagerDuty incident"},
		},
		SendWording: &extensionapi.SendWording{
			Place:      "PagerDuty",
			Usage:      "on PagerDuty, pd:INC-1 posts a note on that incident",
			TargetHint: "a PagerDuty incident: pd:INC-1",
			ReplyHint:  "later notes on that incident",
			Format:     "plain text",
		},
		Features: []extensionapi.Feature{
			extensionapi.FeatureSend,
			extensionapi.FeatureTools,
			extensionapi.FeatureCapabilities,
			extensionapi.FeatureSummary,
			extensionapi.FeatureDisconnect,
			extensionapi.FeatureWebhooks,
			extensionapi.FeatureCommands,
		},
		Capabilities: []extensionapi.CapabilitySpec{
			{Name: "pagerduty", Methods: []string{"incidents"}},
		},
		Tools: []extensionapi.ToolSpec{
			{
				Name:        "pd_incidents",
				Description: "List open PagerDuty incidents.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"status":{"type":"string"}}}`),
				Audience:    []extensionapi.ToolAudience{extensionapi.AudienceAgents, extensionapi.AudiencePersistent},
				Method:      "incidents",
				Safe:        true,
			},
		},
		Commands: []extensionapi.CommandSpec{
			{Name: "status", Short: "Show PagerDuty connection status"},
		},
		Webhooks: []extensionapi.WebhookSpec{
			{Path: "/events", Methods: []string{"POST"}, Public: true},
			{Path: "/internal", Methods: []string{"POST"}, Public: false},
		},
		Needs: []extensionapi.Need{
			extensionapi.NeedDeliver,
			extensionapi.NeedAgentName,
			extensionapi.NeedEntries,
			extensionapi.NeedState,
		},
		ModTypes: `export type Incident = { id: string; title: string }`,
	}

	var capturedHostURL, capturedHostToken string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/manifest" {
			if !extensionapi.VerifyRequest(extSecret, r.Method, r.URL.Path, body, r.Header.Get(extensionapi.HeaderTimestamp), r.Header.Get(extensionapi.HeaderSignature), time.Now()) {
				extensionapi.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid signature")
				return
			}
			capturedHostURL = r.Header.Get(extensionapi.HeaderHostURL)
			capturedHostToken = r.Header.Get(extensionapi.HeaderHostToken)
		}
		switch r.URL.Path {
		case "/manifest":
			extensionapi.WriteJSON(w, http.StatusOK, manifest)
		case "/summary":
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.Summary{Title: "PagerDuty", Connected: connected, Detail: "on-call ready"})
		case "/send":
			var in extensionapi.RemoteSendRequest
			_ = json.Unmarshal(body, &in)
			extensionapi.WriteJSON(w, http.StatusOK, pool.SendResult{ID: in.Target, Via: "pagerduty"})
		case "/call/incidents":
			extensionapi.WriteJSON(w, http.StatusOK, []map[string]string{{"id": "INC-1", "title": "DB latency"}})
		case "/command/status":
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.CommandResponse{
				Done:  true,
				Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: "PagerDuty connected"}},
			})
		case "/disconnect":
			was := connected
			connected = false
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.RemoteDisconnectResponse{WasConnected: was})
		case "/webhook/events":
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.RemoteWebhookResponse{
				Status:     http.StatusOK,
				BodyBase64: base64.StdEncoding.EncodeToString([]byte("public-ok")),
			})
		case "/webhook/internal":
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.RemoteWebhookResponse{
				Status:     http.StatusOK,
				BodyBase64: base64.StdEncoding.EncodeToString([]byte("private-ok")),
			})
		default:
			extensionapi.WriteError(w, http.StatusNotFound, "unknown_method", "not found")
		}
	}))
	defer remote.Close()

	// 1. Add remote extension.
	var addResp struct {
		Name      string              `json:"name"`
		Version   string              `json:"version"`
		HostToken string              `json:"host_token"`
		Needs     []extensionapi.Need `json:"needs"`
	}
	if err := c.Post(context.Background(), "extensions/add", map[string]string{"url": remote.URL, "secret": extSecret}, &addResp); err != nil {
		t.Fatalf("extensions/add: %v", err)
	}
	if addResp.Name != "pagerduty" || addResp.Version != "1.3.0" || !strings.HasPrefix(addResp.HostToken, "cdet_") {
		t.Fatalf("addResp = %+v", addResp)
	}

	// 2. List extensions shows pagerduty.
	var list []ExtensionInfo
	if err := c.Post(context.Background(), "extensions", struct{}{}, &list); err != nil {
		t.Fatalf("extensions list: %v", err)
	}
	found := false
	for _, e := range list {
		if e.Name == "pagerduty" && e.Remote && e.Connected && e.Version == "1.3.0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pagerduty missing from list: %+v", list)
	}

	// 3. Catalog includes pd_incidents and send target while connected.
	var cat ExtensionCatalog
	if err := c.Post(context.Background(), "extensions/catalog", map[string]string{"audience": "agents"}, &cat); err != nil {
		t.Fatalf("extensions/catalog: %v", err)
	}
	if len(cat.Tools) != 1 || cat.Tools[0].Tool.Name != "pd_incidents" {
		t.Fatalf("catalog tools = %+v", cat.Tools)
	}
	if len(cat.SendTargets) != 1 || cat.SendTargets[0].Name != "pagerduty" {
		t.Fatalf("catalog send targets = %+v", cat.SendTargets)
	}

	// 4. Send to pd:INC-1 routes to remote extension and carries Host API token.
	sendRes, err := c.Send(context.Background(), pool.SendRequest{To: "pd:INC-1", Text: "investigating", Agent: "cc-00000001"})
	if err != nil || len(sendRes.Results) != 1 || sendRes.Results[0].Via != "pagerduty" {
		t.Fatalf("Send = %+v, %v", sendRes, err)
	}
	if capturedHostURL != o.srv.URL || !strings.HasPrefix(capturedHostToken, extensionapi.HostTokenPrefix) {
		t.Fatalf("host headers = %q, %q", capturedHostURL, capturedHostToken)
	}

	// 5. Generic method call POST /v1/{org}/ext/pagerduty/incidents and tool call both work.
	var inc []map[string]string
	if err := c.Post(context.Background(), "ext/pagerduty/incidents", map[string]any{}, &inc); err != nil || len(inc) != 1 {
		t.Fatalf("ext call = %+v, %v", inc, err)
	}
	var toolResp struct {
		Text string `json:"text"`
	}
	if err := c.Post(context.Background(), "extensions/tools/pd_incidents/call", map[string]any{"args": map[string]any{}}, &toolResp); err != nil || !strings.Contains(toolResp.Text, "INC-1") {
		t.Fatalf("tool call = %+v, %v", toolResp, err)
	}

	// 6. Declarative CLI command works.
	var cmdResp extensionapi.CommandResponse
	if err := c.Post(context.Background(), "extensions/pagerduty/command", map[string]any{"command": []string{"status"}}, &cmdResp); err != nil {
		t.Fatalf("command: %v", err)
	}
	if len(cmdResp.Steps) != 1 || cmdResp.Steps[0].Text != "PagerDuty connected" {
		t.Fatalf("cmdResp = %+v", cmdResp)
	}

	// 7. Funnel public webhook allowlist: /events (public:true) works on PublicHandler, /internal (public:false) is 404 on PublicHandler but 200 on private mux.
	pub := httptest.NewServer(o.server.PublicHandler())
	defer pub.Close()

	pubReq, _ := http.NewRequest("POST", pub.URL+"/ext/webhooks/org/acme/pagerduty/events", strings.NewReader(`{}`))
	if got := respond(t, pubReq); got != "200 public-ok" {
		t.Fatalf("public webhook on Funnel = %q, want 200 public-ok", got)
	}
	privOnFunnel, _ := http.NewRequest("POST", pub.URL+"/ext/webhooks/org/acme/pagerduty/internal", strings.NewReader(`{}`))
	if got := respond(t, privOnFunnel); !strings.HasPrefix(got, "404 ") {
		t.Fatalf("private webhook reached via Funnel = %q, want 404", got)
	}
	privDirect, _ := http.NewRequest("POST", o.srv.URL+"/ext/webhooks/org/acme/pagerduty/internal", strings.NewReader(`{}`))
	if got := respond(t, privDirect); got != "200 private-ok" {
		t.Fatalf("private webhook on main mux = %q, want 200 private-ok", got)
	}

	// 8. Host API over HTTP enforces needs permissions and org scope.
	hostCall := func(token, path string, body any) (int, []byte) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", o.srv.URL+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	// Approved need: deliver (using the short-lived cde_ token).
	if st, body := hostCall(capturedHostToken, "/v1/ext-host/deliver", map[string]any{
		"org": "acme", "agent": "laptop/cc-00000001", "text": "paged!", "from": "PagerDuty",
	}); st != http.StatusOK {
		t.Fatalf("host deliver = %d %s", st, body)
	}
	waitFor(t, "delivered from remote ext", func() bool { return laptop.sentCount() == 1 })

	// Unapproved need: ask (not in manifest.Needs) -> 403 forbidden!
	if st, body := hostCall(capturedHostToken, "/v1/ext-host/ask", map[string]any{
		"org": "acme", "agent": "laptop/cc-00000001", "question": "status?", "from": "PagerDuty",
	}); st != http.StatusForbidden {
		t.Fatalf("unapproved need ask = %d %s, want 403", st, body)
	}

	// Cross-org call rejected -> 403 forbidden!
	if st, body := hostCall(capturedHostToken, "/v1/ext-host/agent-name", map[string]any{
		"org": "other-org", "agent": "laptop/cc-00000001",
	}); st != http.StatusForbidden {
		t.Fatalf("cross-org host call = %d %s, want 403", st, body)
	}

	// Approved need: agent-name (using static cdet_ token).
	if st, body := hostCall(addResp.HostToken, "/v1/ext-host/agent-name", map[string]any{
		"org": "acme", "agent": "laptop/cc-00000001",
	}); st != http.StatusOK || !strings.Contains(string(body), "Fix Bug") {
		t.Fatalf("host agent-name = %d %s", st, body)
	}

	// Approved need: entries append/list/trim + state get/put + once.
	if st, body := hostCall(addResp.HostToken, "/v1/ext-host/entries/append", map[string]any{
		"org": "acme", "seq": 1, "id": "e1", "data": "hello",
	}); st != http.StatusOK {
		t.Fatalf("entries append = %d %s", st, body)
	}
	if st, body := hostCall(addResp.HostToken, "/v1/ext-host/entries/list", map[string]any{
		"org": "acme", "from": 0,
	}); st != http.StatusOK || !strings.Contains(string(body), `"hello"`) {
		t.Fatalf("entries list = %d %s", st, body)
	}
	if st, body := hostCall(addResp.HostToken, "/v1/ext-host/state/put", map[string]any{
		"org": "acme", "data": map[string]string{"team": "oncall"},
	}); st != http.StatusOK {
		t.Fatalf("state put = %d %s", st, body)
	}
	if st, body := hostCall(addResp.HostToken, "/v1/ext-host/state/get", map[string]any{
		"org": "acme",
	}); st != http.StatusOK || !strings.Contains(string(body), `"oncall"`) {
		t.Fatalf("state get = %d %s", st, body)
	}

	// 9. When disconnected, catalog hides tools & send targets while keeping AllToolNames for Muse.
	connected = false
	if err := c.Post(context.Background(), "extensions/catalog", map[string]string{"audience": "agents"}, &cat); err != nil {
		t.Fatalf("catalog while disconnected: %v", err)
	}
	if len(cat.Tools) != 0 || len(cat.SendTargets) != 0 {
		t.Fatalf("disconnected catalog should hide active tools/targets: %+v", cat)
	}
	if len(cat.AllToolNames) != 1 || cat.AllToolNames[0] != "pd_incidents" {
		t.Fatalf("disconnected catalog AllToolNames = %v", cat.AllToolNames)
	}

	// 10. Remove remote extension.
	if err := c.Post(context.Background(), "extensions/remove", map[string]string{"name": "pagerduty"}, nil); err != nil {
		t.Fatalf("extensions/remove: %v", err)
	}
	// Static token no longer works after removal.
	if st, _ := hostCall(addResp.HostToken, "/v1/ext-host/agent-name", map[string]any{"org": "acme", "agent": "laptop/cc-00000001"}); st != http.StatusUnauthorized {
		t.Fatalf("removed extension host token status = %d, want 401", st)
	}
}

func TestRemoteExtensionAddRequiresOwnerApproval(t *testing.T) {
	o := newOrg(t)
	alice, err := o.server.store.SignIn("github", "u1", "alice@acme.test", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.server.store.db.Exec(`INSERT INTO org_members (org, user_id, role, added_at) VALUES (?, ?, ?, ?)`, "acme", alice.ID, roleOwner, now()); err != nil {
		t.Fatal(err)
	}
	c := o.join(&fakeMachine{name: "laptop"})

	manifest := extensionapi.Manifest{
		Name:       "alerts",
		APIVersion: extensionapi.ManifestAPIVersion,
		Version:    "1.0.0",
		Title:      "Alerts",
		Needs:      []extensionapi.Need{extensionapi.NeedDeliver, extensionapi.NeedEntries},
	}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest" {
			extensionapi.WriteJSON(w, http.StatusOK, manifest)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	defer remote.Close()

	// Without approval header, adding a remote extension in an owned org is refused with approval_required.
	raw, _ := json.Marshal(map[string]string{"url": remote.URL, "secret": "s1"})
	req, _ := http.NewRequest("POST", o.srv.URL+"/v1/acme/extensions/add", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+c.Credential)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(pool.ApprovalHeader, pool.ApprovalAsk)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 approval_required", resp.StatusCode)
	}
	var fail struct {
		Error pool.Error `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&fail)
	if fail.Error.Code != "approval_required" || fail.Error.Approval == nil {
		t.Fatalf("expected approval_required, got %+v", fail.Error)
	}
	// Approval subject names the extension, version, URL, and needs.
	if !strings.Contains(fail.Error.Message, "alerts v1.0.0") || !strings.Contains(fail.Error.Message, "needs: deliver, entries") {
		t.Fatalf("approval message should describe manifest and needs: %q", fail.Error.Message)
	}

	// Owner approves the code, and retry succeeds.
	if err := o.server.store.Approve(fail.Error.Approval.Code, alice.ID); err != nil {
		t.Fatal(err)
	}
	req2, _ := http.NewRequest("POST", o.srv.URL+"/v1/acme/extensions/add", bytes.NewReader(raw))
	req2.Header.Set("Authorization", "Bearer "+c.Credential)
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set(pool.ApprovalHeader, fail.Error.Approval.Poll)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("retry after owner approval = %d %s", resp2.StatusCode, body)
	}
}
