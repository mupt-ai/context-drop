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

	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
)

func runScenarioLinear(t *testing.T, s *e2eStack) {
	owner := s.signInOwner(t, logintest.Person{ID: "303", Email: "linus@linear.test", Name: "Linus", Verified: true})
	inv := owner.createOrgAndMachineInvite("linear-org")
	laptop, laptopLocal := s.joinMachine(t, inv, "laptop", "cc-33333333")

	// 1. Before connecting Linear, none of the linear_* tools appear in MCP tools/list.
	mcp := laptop.startMCP()
	beforeTools := mcp.listTools()
	for _, name := range beforeTools {
		if strings.HasPrefix(name, "linear_") {
			t.Fatalf("linear tool %q should not be exposed before Linear is connected (tools=%v)", name, beforeTools)
		}
	}

	// 2. Connect Linear via fake OAuth through real context-drop-server -> context-drop-linear -> fakeLinearAPI!
	var connResp struct {
		URL string `json:"url"`
	}
	if st, body := owner.api(http.MethodPost, "connections/linear/connect?org=linear-org", nil, &connResp); st != http.StatusOK || connResp.URL == "" {
		t.Fatalf("POST connections/linear/connect: status=%d body=%s", st, body)
	}
	authURL, err := url.Parse(connResp.URL)
	if err != nil {
		t.Fatalf("parse linear auth URL %q: %v", connResp.URL, err)
	}
	if authURL.Host != "linear.app" || authURL.Query().Get("redirect_uri") != s.coreURL+"/v1/linear/oauth" {
		t.Fatalf("unexpected linear authorize URL: %s", connResp.URL)
	}
	callbackURL := authURL.Query().Get("redirect_uri") + "?" + url.Values{
		"code":  {"lin-e2e-oauth-code"},
		"state": {authURL.Query().Get("state")},
	}.Encode()
	finalURL, _ := owner.followNoRedirect(callbackURL)
	if finalURL.Fragment != "connections/linear=connected" {
		t.Fatalf("Linear OAuth callback ended at %s, want #connections/linear=connected", finalURL)
	}

	// Verify fakeLinearAPI received the real OAuth authorization_code exchange.
	s.linear.mu.Lock()
	grants := slices.Clone(s.linear.oauthGrants)
	codes := slices.Clone(s.linear.oauthCodes)
	s.linear.mu.Unlock()
	if !slices.Contains(grants, "authorization_code") || !slices.Contains(codes, "lin-e2e-oauth-code") {
		t.Fatalf("fakeLinearAPI oauth calls: grants=%v codes=%v", grants, codes)
	}

	// 3. Connected! MCP tools/list now exposes linear_* tools and linear_issues queries fakeLinearAPI.
	afterTools := mcp.listTools()
	for _, want := range []string{"linear_issues", "linear_issue", "linear_read", "linear_teams", "linear_api"} {
		if !slices.Contains(afterTools, want) {
			t.Fatalf("expected %q in MCP tools/list after connecting Linear, got %v", want, afterTools)
		}
	}
	issuesText, isErr := mcp.callTool("linear_issues", map[string]any{"team": "ENG"})
	if isErr || !strings.Contains(issuesText, "ENG-42") {
		t.Fatalf("MCP linear_issues failed: isErr=%v text=%q", isErr, issuesText)
	}

	// 4. Agent comments on linear:ENG-42 -> routed through context-drop-linear -> fakeLinearAPI GraphQL commentCreate.
	sendRes, err := laptop.poolClient.Send(context.Background(), pool.SendRequest{
		To: "linear:ENG-42", Text: "Which cluster should we deploy to?", Agent: "cc-33333333",
	})
	if err != nil || len(sendRes.Results) != 1 || sendRes.Results[0].ID != "linear:ENG-42" {
		t.Fatalf("Send linear:ENG-42 = %+v, %v", sendRes, err)
	}
	comments := s.linear.commentBodies()
	if len(comments) == 0 || !strings.Contains(comments[len(comments)-1], "Which cluster should we deploy to?") {
		t.Fatalf("fakeLinearAPI did not record comment: %v", comments)
	}

	// 5. Human replies on Linear -> signed webhook to /v1/linear/events -> context-drop-linear -> Host API /deliver -> laptop agent!
	// First verify bad signature is refused (401).
	badBody, badHdrs := s.linear.signCommentEvent("wrong-webhook-secret", "lin-reply-bad", "Sam", "should be rejected")
	badReq, _ := http.NewRequest(http.MethodPost, s.coreURL+"/v1/linear/events", bytes.NewReader(badBody))
	for k, vs := range badHdrs {
		badReq.Header[k] = vs
	}
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad Linear webhook signature = %d, want 401", badResp.StatusCode)
	}

	// Valid signed comment webhook delivers back to laptop/cc-33333333.
	hookBody, hookHdrs := s.linear.signCommentEvent(testLinearWebhook, "lin-reply-1", "Sam", "Deploy to us-west-2.")
	hookReq, _ := http.NewRequest(http.MethodPost, s.coreURL+"/v1/linear/events", bytes.NewReader(hookBody))
	for k, vs := range hookHdrs {
		hookReq.Header[k] = vs
	}
	hookResp, err := http.DefaultClient.Do(hookReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = hookResp.Body.Close()
	if hookResp.StatusCode != http.StatusOK {
		t.Fatalf("valid Linear webhook status = %d, want 200", hookResp.StatusCode)
	}

	poll(t, 10*time.Second, "Linear reply delivered to laptop/cc-33333333", func() bool {
		for _, m := range laptopLocal.deliveries() {
			if m.Session == "cc-33333333" && strings.Contains(m.Text, "Deploy to us-west-2.") && strings.Contains(m.Text, "linear:ENG-42") {
				return true
			}
		}
		return false
	})

	// 6. Disconnect Linear via real `cdrop linear uninstall` with owner approval -> linear_* tools disappear!
	if out, stderr, code, err := laptop.runWithOwnerApproval(owner, "linear", "uninstall"); err != nil || code == "" {
		t.Fatalf("cdrop linear uninstall: err=%v code=%q out=%s stderr=%s", err, code, out, stderr)
	}
	disconnTools := mcp.listTools()
	for _, name := range disconnTools {
		if strings.HasPrefix(name, "linear_") {
			t.Fatalf("linear tool %q still exposed after disconnect (tools=%v)", name, disconnTools)
		}
	}
}
