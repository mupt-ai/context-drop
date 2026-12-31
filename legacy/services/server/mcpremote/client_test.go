package mcpremote_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/services/server/mcpremote"
	"contextdrop.dev/context-drop/legacy/services/server/mcpremote/mcptest"
)

func server(t *testing.T) *mcptest.Server {
	t.Helper()
	s := mcptest.New(
		mcptest.Tool{Name: "list_issues", About: "List issues.", ReadOnly: true, Input: `{"type":"object","properties":{"team":{"type":"string"}}}`,
			Answer: func(a map[string]any) (string, any, bool) {
				return "ENG-1 in " + a["team"].(string), map[string]any{"ids": []string{"ENG-1"}}, false
			}},
		mcptest.Tool{Name: "delete_issue", Answer: func(map[string]any) (string, any, bool) { return "no such issue", nil, true }})
	t.Cleanup(s.Close)
	return s
}

func TestListAndCall(t *testing.T) {
	s, c, ctx := server(t), mcpremote.NewClient(true), context.Background()
	list, err := c.List(ctx, s.Endpoint(), mcpremote.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	if list.Title != "Tracker" || len(list.Tools) != 2 {
		t.Fatalf("listed %+v", list)
	}
	for _, tool := range list.Tools {
		if tool.ReadOnly != (tool.Name == "list_issues") {
			t.Errorf("%s read-only: %v", tool.Name, tool.ReadOnly)
		}
	}
	res, err := c.Call(ctx, s.Endpoint(), mcpremote.Auth{}, "list_issues", json.RawMessage(`{"team":"ENG"}`))
	if err != nil || res.IsError || res.Text != "ENG-1 in ENG" || string(res.Structured) != `{"ids":["ENG-1"]}` {
		t.Fatalf("call = %+v, %v", res, err)
	}
	if res, err = c.Call(ctx, s.Endpoint(), mcpremote.Auth{}, "delete_issue", nil); err != nil || !res.IsError || res.Text != "no such issue" {
		t.Fatalf("a tool that failed = %+v, %v, want its result", res, err)
	}
}

func TestARefusalIsTold(t *testing.T) {
	s, c, ctx := server(t), mcpremote.NewClient(true), context.Background()
	s.NeedKey("Bearer k")
	_, err := c.List(ctx, s.Endpoint(), mcpremote.Bearer("wrong"))
	if se, ok := mcpremote.Unauthorized(err); !ok || se.Code != http.StatusUnauthorized {
		t.Fatalf("err %v, want the server's 401", err)
	}
	if _, err := c.List(ctx, s.Endpoint(), mcpremote.Bearer("k")); err != nil {
		t.Fatal(err)
	}
	if c.SignsIn(ctx, s.Endpoint(), nil) {
		t.Fatal("a server that takes a key is said to sign people in")
	}
}

func TestPrivateAddressesAreRefused(t *testing.T) {
	s := server(t)
	if _, err := mcpremote.NewClient(false).List(context.Background(), s.Endpoint(), mcpremote.Auth{}); err == nil || !strings.Contains(err.Error(), "private address") {
		t.Fatalf("err %v, want a loopback server refused", err)
	}
	for _, u := range []string{"http://mcp.example.com/mcp", "ftp://x", "https://me:pw@x.example/mcp", "mcp.example.com"} {
		if mcpremote.CheckURL(u) == nil {
			t.Errorf("%s was taken", u)
		}
	}
}

// approve follows the sign-in's link to the code the authorization server sends back.
func approve(t *testing.T, link string) url.Values {
	t.Helper()
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := hc.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	to, err := res.Location()
	if err != nil {
		t.Fatalf("the authorization server answered %d", res.StatusCode)
	}
	return to.Query()
}

func TestSignInRefreshAndRevoke(t *testing.T) {
	s, c, ctx := server(t), mcpremote.NewClient(true), context.Background()
	s.NeedSignIn()
	_, err := c.List(ctx, s.Endpoint(), mcpremote.Auth{})
	se, ok := mcpremote.Unauthorized(err)
	if !ok || !c.SignsIn(ctx, s.Endpoint(), se.Challenge) {
		t.Fatalf("err %v, want a 401 that says where to sign in", err)
	}
	o, err := c.StartOAuth(ctx, mcpremote.SignIn{Endpoint: s.Endpoint(), Redirect: "https://core.example/ext/oauth/mcp", Challenge: se.Challenge})
	if err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("v", 43)
	q := approve(t, o.Link("st", verifier))
	if q.Get("state") != "st" {
		t.Fatalf("sent back %v", q)
	}
	if _, err := c.Finish(ctx, o, q.Get("code"), verifier, "https://evil.example"); err == nil {
		t.Fatal("an answer from another issuer was taken")
	}
	if _, err := c.Finish(ctx, o, q.Get("code"), verifier, ""); err == nil {
		t.Fatal("an answer without the promised issuer was taken")
	}
	tok, err := c.Finish(ctx, o, q.Get("code"), verifier, q.Get("iss"))
	if err != nil || tok.Refresh == "" || time.Until(tok.Expiry) < 50*time.Minute {
		t.Fatalf("token %+v, %v", tok, err)
	}
	if _, err := c.List(ctx, s.Endpoint(), mcpremote.Bearer(tok.Access)); err != nil {
		t.Fatal(err)
	}
	next, err := c.Refresh(ctx, o, tok)
	if err != nil || next.Access == tok.Access || next.Refresh == tok.Refresh {
		t.Fatalf("refreshed %+v, %v", next, err)
	}
	if _, err := c.Refresh(ctx, o, tok); !errors.Is(err, mcpremote.ErrSignInAgain) {
		t.Fatalf("a spent refresh token = %v, want ErrSignInAgain", err)
	}
	if err := c.RevokeToken(ctx, o, next); err != nil || len(s.Revoked()) != 1 || s.Revoked()[0] != next.Refresh {
		t.Fatalf("revoked %v, %v", s.Revoked(), err)
	}

	// Signing in again uses the client registered before.
	again, err := c.StartOAuth(ctx, mcpremote.SignIn{Endpoint: s.Endpoint(), Redirect: o.Redirect, Last: o})
	if err != nil || again.ClientID != o.ClientID {
		t.Fatalf("signed in again as %q, %v; want %q", again.ClientID, err, o.ClientID)
	}
}

func TestAServerOnAPrivateNetworkRegistersAClient(t *testing.T) {
	s, c, ctx := server(t), mcpremote.NewClient(true), context.Background()
	s.NeedSignIn()
	const private, public = "https://100.71.0.1:8000/oauth/mcp-client.json", "https://8.8.8.8/oauth/mcp-client.json"
	in := mcpremote.SignIn{Endpoint: s.Endpoint(), Redirect: "https://core.example/ext/oauth/mcp", Metadata: public}
	if o, err := c.StartOAuth(ctx, in); err != nil || o.ClientID != public {
		t.Fatalf("signs in as %q, %v; want its document", o.ClientID, err)
	}
	in.Metadata = private
	in.Last = mcpremote.OAuth{Issuer: s.Server.URL, Redirect: in.Redirect, ClientID: private}
	if o, err := c.StartOAuth(ctx, in); err != nil || o.ClientID == "" || o.ClientID == private {
		t.Fatalf("signs in as %q, %v; want a client it registered", o.ClientID, err)
	}
}

func TestSigningInFollowsNoRedirect(t *testing.T) {
	var took bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		took = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"a","token_type":"Bearer"}`))
	}))
	defer elsewhere.Close()
	at := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
	defer at.Close()
	o := mcpremote.OAuth{ClientID: "c", ClientSecret: "s", TokenURL: at.URL}
	if _, err := mcpremote.NewClient(true).Finish(context.Background(), o, "code", "verifier", ""); err == nil || took {
		t.Fatalf("err %v, code sent on: %v", err, took)
	}
}
