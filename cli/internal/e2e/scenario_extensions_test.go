package e2e

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensionapi/remote"
	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
)

func runScenarioExtensions(t *testing.T, s *e2eStack) {
	owner := s.signInOwner(t, logintest.Person{ID: "202", Email: "grace@ext.test", Name: "Grace", Verified: true})
	inv := owner.createOrgAndMachineInvite("ext-org")
	laptop, laptopLocal := s.joinMachine(t, inv, "laptop", "cc-22222222")

	// Build a remote extension using the Go HTTP helpers (`cli/extensionapi/remote`).
	// It requests ONLY deliver, agent_name, state (explicitly NOT ask or entries).
	const extSecret = "incident-ext-hmac-secret"
	var connected atomic.Bool
	manifest := extensionapi.Manifest{
		Name:        "incident",
		APIVersion:  extensionapi.ManifestAPIVersion,
		Version:     "1.4.0",
		Title:       "Incident",
		Description: "Track and page incidents.",
		Targets: []extensionapi.TargetSpec{
			{Prefix: "inc:", Example: "inc:42", Description: "post an update on an incident"},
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
			{Name: "incident", Methods: []string{"list", "probe_host"}},
		},
		Tools: []extensionapi.ToolSpec{
			{
				Name:        "incident_list",
				Description: "List active incidents.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
				Audience:    []extensionapi.ToolAudience{extensionapi.AudienceAgents},
				Method:      "list",
				Safe:        true,
			},
		},
		Commands: []extensionapi.CommandSpec{
			{Name: "status", Short: "Show incident extension status"},
		},
		Webhooks: []extensionapi.WebhookSpec{
			{Path: "/events", Methods: []string{"POST"}, Public: true},
			{Path: "/internal", Methods: []string{"POST"}, Public: false},
		},
		Needs: []extensionapi.Need{
			extensionapi.NeedDeliver,
			extensionapi.NeedAgentName,
			extensionapi.NeedState,
		},
	}

	extSrv, err := remote.New(manifest, remote.WithSecret(extSecret))
	if err != nil {
		t.Fatalf("remote.New: %v", err)
	}
	extSrv.OnSummary(func(_ *remote.Context, _ string) (extensionapi.Summary, error) {
		return extensionapi.Summary{Title: "Incident", Connected: connected.Load(), Detail: "on-call"}, nil
	}).OnSend(func(ctx *remote.Context, req extensionapi.RemoteSendRequest) (pool.SendResult, *pool.Error) {
		if err := ctx.Host.PutState(ctx, req.Org, map[string]string{"last_target": req.Target, "last_text": req.Text}); err != nil {
			return pool.SendResult{}, pool.Errorf("failed", "%v", err)
		}
		return pool.SendResult{ID: req.Target, Via: "incident", Delivered: true}, nil
	}).OnCall("list", func(ctx *remote.Context, c extensionapi.Caller, _ json.RawMessage) (any, error) {
		var st map[string]string
		_, _ = ctx.Host.GetState(ctx, c.Org, &st)
		return map[string]any{"incidents": []string{"inc:42"}, "last": st["last_text"]}, nil
	}).OnCall("probe_host", func(ctx *remote.Context, c extensionapi.Caller, _ json.RawMessage) (any, error) {
		name, err := ctx.Host.AgentName(ctx, c.Org, "laptop/cc-22222222")
		if err != nil {
			return nil, err
		}
		_, askErr := ctx.Host.Ask(ctx, c.Org, "laptop/cc-22222222", "status?", "Incident")
		_, crossOrgErr := ctx.Host.AgentName(ctx, "other-org", "laptop/cc-22222222")
		return map[string]any{
			"agent_name":    name,
			"ask_error":     errString(askErr),
			"cross_org_err": errString(crossOrgErr),
		}, nil
	}).OnCommand("status", func(_ *remote.Context, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
		state := "disconnected"
		if connected.Load() {
			state = "connected"
		}
		return extensionapi.CommandResponse{
			Done:  true,
			Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: "incident(" + req.Org + "): " + state}},
		}, nil
	}).OnWebhook("/events", func(ctx *remote.Context, req extensionapi.RemoteWebhookRequest) (extensionapi.RemoteWebhookResponse, error) {
		raw, _ := base64.StdEncoding.DecodeString(req.BodyBase64)
		var ev struct {
			Incident string `json:"incident"`
			Alert    string `json:"alert"`
		}
		_ = json.Unmarshal(raw, &ev)
		if err := ctx.Host.Deliver(ctx, req.Org, "laptop/cc-22222222", "webhook "+ev.Incident+": "+ev.Alert, "Incident"); err != nil {
			return extensionapi.RemoteWebhookResponse{
				Status:     http.StatusBadGateway,
				BodyBase64: base64.StdEncoding.EncodeToString([]byte(err.Error())),
			}, nil
		}
		return extensionapi.RemoteWebhookResponse{
			Status:     http.StatusOK,
			BodyBase64: base64.StdEncoding.EncodeToString([]byte("forwarded-ok")),
		}, nil
	}).OnDisconnect(func(_ *remote.Context, _ string) (bool, error) {
		was := connected.Swap(false)
		return was, nil
	})

	extHTTP := httptest.NewServer(extSrv)
	t.Cleanup(extHTTP.Close)

	// 1. Add remote extension via real `cdrop extension add` with owner approval!
	addOut, addErr, addCode, err := laptop.runWithOwnerApproval(owner, "extension", "add", extHTTP.URL, "--secret", extSecret, "--json")
	if err != nil {
		t.Fatalf("cdrop extension add: %v\nstdout: %s\nstderr: %s", err, addOut, addErr)
	}
	if addCode == "" {
		t.Fatalf("expected owner approval prompt on extension add; stderr=%q", addErr)
	}
	if !strings.Contains(addErr, "incident v1.4.0") || !strings.Contains(addErr, "needs: deliver, agent_name, state") {
		t.Fatalf("approval stderr should surface manifest + needs, got %q", addErr)
	}
	var addResp struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		HostToken string `json:"host_token"`
	}
	if err := json.Unmarshal([]byte(addOut), &addResp); err != nil || addResp.Name != "incident" || !strings.HasPrefix(addResp.HostToken, "cdet_") {
		t.Fatalf("unexpected extension add JSON: %s (err=%v)", addOut, err)
	}

	// Verify `cdrop extension list` shows incident.
	lsOut, lsErr, err := laptop.run("extension", "list")
	if err != nil || !strings.Contains(lsOut, "incident") || !strings.Contains(lsOut, "remote") {
		t.Fatalf("cdrop extension list: err=%v out=%s stderr=%s", err, lsOut, lsErr)
	}

	// 2. Tools appear/disappear in MCP `tools/list` as the org connects/disconnects.
	mcp := laptop.startMCP()
	if slices.Contains(mcp.listTools(), "incident_list") {
		t.Fatalf("incident_list should NOT appear while disconnected")
	}

	connected.Store(true)
	if !slices.Contains(mcp.listTools(), "incident_list") {
		t.Fatalf("incident_list MUST appear once connected")
	}

	// Exercise Send (which exercises HostClient.PutState) and MCP tool call (HostClient.GetState) and declarative CLI command.
	if out, stderr, err := laptop.run("send", "inc:42", "mitigating latency"); err != nil {
		t.Fatalf("cdrop send inc:42: %v\nout=%s stderr=%s", err, out, stderr)
	}
	toolText, isErr := mcp.callTool("incident_list", map[string]any{})
	if isErr || !strings.Contains(toolText, "mitigating latency") {
		t.Fatalf("MCP incident_list: isErr=%v text=%q", isErr, toolText)
	}
	cmdOut, cmdErr, err := laptop.run("extension", "run", "incident", "status")
	if err != nil || !strings.Contains(cmdOut, "incident(ext-org): connected") {
		t.Fatalf("cdrop extension run incident status: err=%v out=%q stderr=%q", err, cmdOut, cmdErr)
	}

	// 3. Public webhook is forwarded -> remote extension calls HostClient.Deliver -> reaches live agent!
	whResp, err := http.Post(s.coreURL+"/ext/webhooks/org/ext-org/incident/events", "application/json", strings.NewReader(`{"incident":"inc:42","alert":"p99 spike"}`))
	if err != nil {
		t.Fatalf("POST public webhook: %v", err)
	}
	whBody, _ := io.ReadAll(whResp.Body)
	_ = whResp.Body.Close()
	if whResp.StatusCode != http.StatusOK || string(whBody) != "forwarded-ok" {
		t.Fatalf("public webhook = %d %q, want 200 forwarded-ok", whResp.StatusCode, whBody)
	}
	poll(t, 5*time.Second, "webhook alert delivered to agent", func() bool {
		for _, m := range laptopLocal.deliveries() {
			if strings.Contains(m.Text, "webhook inc:42: p99 spike") {
				return true
			}
		}
		return false
	})

	// Undeclared webhook path is rejected with 404.
	badWH, err := http.Post(s.coreURL+"/ext/webhooks/org/ext-org/incident/undeclared", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = badWH.Body.Close()
	if badWH.StatusCode != http.StatusNotFound {
		t.Fatalf("undeclared webhook status = %d, want 404", badWH.StatusCode)
	}

	// 4. Host API permissions (`needs`) enforced both via short-lived cde_ token and static cdet_ token.
	var probeOut struct {
		AgentName   string `json:"agent_name"`
		AskError    string `json:"ask_error"`
		CrossOrgErr string `json:"cross_org_err"`
	}
	if err := laptop.poolClient.Post(t.Context(), "ext/incident/probe_host", map[string]any{}, &probeOut); err != nil {
		t.Fatalf("ext/incident/probe_host: %v", err)
	}
	if probeOut.AgentName != "Agent cc-22222222" {
		t.Fatalf("approved agent_name need failed: %+v", probeOut)
	}
	if !strings.Contains(probeOut.AskError, "not approved for host permission ask") {
		t.Fatalf("unapproved ask need should be forbidden, got %q", probeOut.AskError)
	}
	if !strings.Contains(probeOut.CrossOrgErr, "scoped to org ext-org") {
		t.Fatalf("cross-org Host API call should be forbidden, got %q", probeOut.CrossOrgErr)
	}

	// Direct static cdet_ token checks: approved state works, unapproved entries/list returns 403.
	hostPost := func(tok, path string, body any) int {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, s.coreURL+"/v1/ext-host/"+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if st := hostPost(addResp.HostToken, "state/get", map[string]any{"org": "ext-org"}); st != http.StatusOK {
		t.Fatalf("cdet_ approved state/get = %d, want 200", st)
	}
	if st := hostPost(addResp.HostToken, "entries/list", map[string]any{"org": "ext-org", "from": 0}); st != http.StatusForbidden {
		t.Fatalf("cdet_ unapproved entries/list = %d, want 403", st)
	}

	// 5. Disconnect -> tools disappear again!
	connected.Store(false)
	if slices.Contains(mcp.listTools(), "incident_list") {
		t.Fatalf("incident_list should disappear after disconnect")
	}

	// 6. Remove extension through owner approval -> cdet_ token is immediately revoked (401).
	if rmOut, rmErr, rmCode, err := laptop.runWithOwnerApproval(owner, "extension", "remove", "incident"); err != nil || rmCode == "" {
		t.Fatalf("cdrop extension remove incident: err=%v code=%q out=%s stderr=%s", err, rmCode, rmOut, rmErr)
	}
	if st := hostPost(addResp.HostToken, "state/get", map[string]any{"org": "ext-org"}); st != http.StatusUnauthorized {
		t.Fatalf("removed extension cdet_ token = %d, want 401", st)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
