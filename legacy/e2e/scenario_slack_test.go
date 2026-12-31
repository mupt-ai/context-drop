package e2e

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/logintest"
)

func runScenarioSlack(t *testing.T, s *e2eStack) {
	owner := s.signInOwner(t, logintest.Person{ID: "404", Email: "sara@slack.test", Name: "Sara", Verified: true})
	inv := owner.createOrgAndMachineInvite("slack-org")
	laptop, laptopLocal := s.joinMachine(t, inv, "laptop", "cc-44444444")

	// 1. Before connecting Slack, slack_read is not exposed in MCP tools/list.
	mcp := laptop.startMCP()
	if slices.Contains(mcp.listTools(), "slack_read") {
		t.Fatalf("slack_read should not be exposed before Slack is connected")
	}

	// 2. Create the org's own Slack app via POST /v1/slack-org/slack/setup (with owner approval)
	// and complete the OAuth install against /v1/slack/oauth.
	var setupRes struct {
		AppID      string `json:"app_id"`
		InstallURL string `json:"install_url"`
	}
	client := laptop.poolClient
	approved := false
	client.AskOwner = func(_ string, a agentapi.Approval) {
		approved = true
		go owner.approveCode(a.Code)
	}
	if err := client.Post(context.Background(), "slack/setup", map[string]any{
		"name":          "Acme Agents",
		"refresh_token": "xoxe-e2e-refresh",
	}, &setupRes); err != nil {
		t.Fatalf("approved slack/setup failed: %v", err)
	}
	if !approved {
		t.Fatalf("expected slack/setup to require owner approval")
	}
	if setupRes.AppID != "A0E2EORG" || setupRes.InstallURL == "" {
		t.Fatalf("unexpected slack/setup result: %+v", setupRes)
	}
	installURL, err := url.Parse(setupRes.InstallURL)
	if err != nil {
		t.Fatalf("parse install URL %q: %v", setupRes.InstallURL, err)
	}
	// Complete the Slack OAuth callback on /v1/slack/oauth.
	cbURL := s.coreURL + "/v1/slack/oauth?" + url.Values{
		"code":  {"slack-e2e-oauth-code"},
		"state": {installURL.Query().Get("state")},
	}.Encode()
	cbResp, err := http.Get(cbURL)
	if err != nil {
		t.Fatalf("GET /v1/slack/oauth: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/slack/oauth status = %d, want 200", cbResp.StatusCode)
	}

	// 3. Connected! MCP tools/list now exposes slack_read.
	afterTools := mcp.listTools()
	if !slices.Contains(afterTools, "slack_read") {
		t.Fatalf("expected slack_read in MCP tools/list after connecting Slack, got %v", afterTools)
	}

	// 4. Agent posts to #deploys -> routed through in-process Slack -> fakeSlackAPI chat.postMessage.
	sendRes, err := laptop.poolClient.Send(context.Background(), agentapi.SendRequest{
		To: "#deploys", Text: "Ready to cut v2?", Agent: "cc-44444444",
	})
	if err != nil || len(sendRes.Results) != 1 || !strings.HasPrefix(sendRes.Results[0].ID, "slack:C0123DEPLOYS/") {
		t.Fatalf("Send #deploys = %+v, %v", sendRes, err)
	}
	threadTS := strings.TrimPrefix(sendRes.Results[0].ID, "slack:C0123DEPLOYS/")
	posted := s.slack.postedMessages()
	if len(posted) == 0 || !strings.Contains(posted[len(posted)-1].Text, "Ready to cut v2?") {
		t.Fatalf("fakeSlackAPI did not record post: %+v", posted)
	}

	// Call MCP slack_read on #deploys and confirm the message appears.
	readText, isErr := mcp.callTool("slack_read", map[string]any{"target": "#deploys"})
	if isErr || !strings.Contains(readText, "Ready to cut v2?") {
		t.Fatalf("MCP slack_read failed: isErr=%v text=%q", isErr, readText)
	}

	// 5. Human replies in that thread -> signed webhook to /v1/slack/events/slack-org -> laptop agent!
	// Bad signature is rejected with 401.
	badBody, badHdrs := s.slack.signEvent("wrong-signing-secret", "EvBadSig", map[string]any{
		"type": "message", "user": "U0000ALX", "channel": "C0123DEPLOYS", "channel_type": "channel",
		"text": "should be rejected", "ts": "1700000900.000100", "thread_ts": threadTS,
	})
	badReq, _ := http.NewRequest(http.MethodPost, s.coreURL+"/v1/slack/events/slack-org", bytes.NewReader(badBody))
	for k, vs := range badHdrs {
		badReq.Header[k] = vs
	}
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad Slack webhook signature = %d, want 401", badResp.StatusCode)
	}

	// Valid signature delivers the reply back to laptop/cc-44444444.
	hookBody, hookHdrs := s.slack.signEvent("e2e-slack-org-ssec", "EvReply1", map[string]any{
		"type": "message", "user": "U0000ALX", "channel": "C0123DEPLOYS", "channel_type": "channel",
		"text": "Ship it!", "ts": "1700000901.000100", "thread_ts": threadTS,
	})
	hookReq, _ := http.NewRequest(http.MethodPost, s.coreURL+"/v1/slack/events/slack-org", bytes.NewReader(hookBody))
	for k, vs := range hookHdrs {
		hookReq.Header[k] = vs
	}
	hookResp, err := http.DefaultClient.Do(hookReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = hookResp.Body.Close()
	if hookResp.StatusCode != http.StatusOK {
		t.Fatalf("valid Slack webhook status = %d, want 200", hookResp.StatusCode)
	}

	poll(t, 10*time.Second, "Slack reply delivered to laptop/cc-44444444", func() bool {
		for _, m := range laptopLocal.deliveries() {
			if m.Session == "cc-44444444" && strings.Contains(m.Text, "Ship it!") && strings.Contains(m.Text, threadTS) {
				return true
			}
		}
		return false
	})

	// 6. Disconnect Slack via real `cdrop slack disconnect` with owner approval -> slack_read disappears!
	if out, stderr, code, err := laptop.runWithOwnerApproval(owner, "slack", "disconnect"); err != nil || code == "" {
		t.Fatalf("cdrop slack disconnect: err=%v code=%q out=%s stderr=%s", err, code, out, stderr)
	}
	if slices.Contains(mcp.listTools(), "slack_read") {
		t.Fatalf("slack_read still exposed after disconnect")
	}
}
