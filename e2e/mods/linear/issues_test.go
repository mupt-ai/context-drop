package linear_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/linear"
	lin "contextdrop.dev/context-drop/extensions/linear/api"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/storage"
)

const issue = "10000000-0000-4000-8000-000000000007"

type exchange struct {
	operation string
	variables map[string]any
	response  string
}

type upstream struct {
	t       *testing.T
	pending []exchange
}

func (u *upstream) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "linear.invalid" || r.Method != "POST" || len(u.pending) == 0 {
		u.t.Error("unexpected provider request")
		return nil, errors.New("unexpected request")
	}
	want := u.pending[0]
	u.pending = u.pending[1:]
	if want.operation == "token" {
		if r.URL.Path != "/token" || r.FormValue("code") != "example" {
			u.t.Error("invalid token exchange")
		}
	} else {
		var body struct {
			Query     string
			Variables map[string]any
		}
		if r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "Bearer fixture-token" || json.NewDecoder(r.Body).Decode(&body) != nil || !strings.Contains(body.Query, want.operation) || !reflect.DeepEqual(body.Variables, want.variables) {
			u.t.Errorf("invalid GraphQL request for %s: %v", want.operation, body.Variables)
		}
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(want.response))}, nil
}

func TestIssueWorkflow(t *testing.T) {
	db := demo.FreshDatabase(t)
	u := &upstream{t: t}
	cfg := extensions.Config{
		APIURL: "https://linear.invalid/graphql", TokenURL: "https://linear.invalid/token",
		AuthorizeURL: "https://linear.invalid/authorize", RedirectURL: "https://linear.invalid/linear/oauth",
		ClientID: "fixture", ClientSecret: "fixture", WebhookSecret: "fixture", Key: make([]byte, 32), Transport: u,
	}
	start := func(def modkit.Definition) *modkit.Host {
		r := core.New(core.Config{Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			return core.Identity{ID: "person:" + token, Namespace: "test"}, nil
		}, Authorize: func(_ context.Context, id core.Identity, a core.Access) bool {
			return id.ID != "person:reader" || a.Name != lin.UpdateIssueMethod
		}})
		h := modkit.NewHost(r, "test")
		t.Cleanup(func() { h.Close(); r.Close() })
		if err := h.Install(storage.Postgres(db, "test", storage.Schema{Mod: lin.Name, Migrations: linear.Migrations(), Statements: linear.Statements()}), def); err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := start(linear.Mod(cfg))
	call := func(user, name string, in any) core.Response {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"name": name, "input": in})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/invoke", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+user)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out core.Response
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || strings.Contains(w.Body.String(), "fixture-token") || strings.Contains(w.Body.String(), "private-error") {
			t.Fatal("invalid or sensitive relay response")
		}
		if len(u.pending) != 0 {
			t.Fatalf("missing upstream %s: %v", u.pending[0].operation, out.Error)
		}
		return out
	}
	auth := call("editor", lin.ConnectMethod, struct{}{})
	var grant struct{ URL string }
	if json.Unmarshal(auth.Result, &grant) != nil {
		t.Fatal(auth.Error)
	}
	link, err := url.Parse(grant.URL)
	if err != nil {
		t.Fatal(err)
	}
	u.pending = []exchange{{"token", nil, `{"access_token":"fixture-token"}`}, {"viewer", nil, `{"data":{"viewer":{"id":"bot"},"organization":{"id":"org"}}}`}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/linear/oauth?code=example&state="+url.QueryEscape(link.Query().Get("state")), nil))
	if w.Code != 204 {
		t.Fatal(w.Code)
	}

	search := lin.SearchInput{Account: "org", Query: `a "quoted" term`}
	u.pending = []exchange{{"searchIssues", map[string]any{"term": search.Query}, `{"data":{"organization":{"id":"org"},"searchIssues":{"nodes":[{"id":"` + issue + `","identifier":"OPS-7","title":"Example","description":"private-error"}],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}`}}
	out := call("reader", lin.SearchMethod, search)
	var page lin.SearchResult
	if json.Unmarshal(out.Result, &page) != nil || len(page.Issues) != 1 || page.Issues[0].ID != issue || page.Issues[0].Identifier != "OPS-7" || page.Cursor != "next" {
		t.Fatal(out.Error, page)
	}
	search.Cursor = page.Cursor
	u.pending = []exchange{{"searchIssues", map[string]any{"term": search.Query, "after": "next"}, `{"data":{"organization":{"id":"other"},"searchIssues":{"nodes":[]}}}`}}
	if call("reader", lin.SearchMethod, search).Error == nil {
		t.Fatal("accepted another organization")
	}

	empty := ""
	edit := lin.UpdateIssueInput{Account: "org", Target: issue, Confirm: true, Description: &empty}
	denied := func(user string) {
		t.Helper()
		if e := call(user, lin.UpdateIssueMethod, edit).Error; e == nil || e.Code != "denied" {
			t.Fatalf("expected permission denial, got %v", e)
		}
	}
	denied("editor") // not installed by default, even for an authorized editor
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h = start(linear.ModWithIssueUpdates(cfg))
	denied("reader")
	for _, bad := range []lin.UpdateIssueInput{
		{Target: issue, Confirm: true, Description: &empty},
		{Account: "other", Target: issue, Confirm: true, Description: &empty},
		{Account: "org", Target: "OPS-7", Confirm: true, Description: &empty},
		{Account: "org", Target: issue, Description: &empty},
		{Account: "org", Target: issue, Confirm: true},
	} {
		if call("editor", lin.UpdateIssueMethod, bad).Error == nil {
			t.Fatal("accepted unsafe edit", bad)
		}
	}
	check := exchange{"issue(", map[string]any{"id": issue}, `{"data":{"organization":{"id":"org"},"issue":{"id":"` + issue + `"}}}`}
	wrongOrg := check
	wrongOrg.response = `{"data":{"organization":{"id":"other"},"issue":{"id":"` + issue + `"}}}`
	u.pending = []exchange{wrongOrg}
	if call("editor", lin.UpdateIssueMethod, edit).Error == nil {
		t.Fatal("accepted a token for a different organization")
	}
	mismatch := check
	mismatch.response = `{"data":{"organization":{"id":"org"},"issue":{"id":"other"}}}`
	u.pending = []exchange{mismatch}
	if call("editor", lin.UpdateIssueMethod, edit).Error == nil {
		t.Fatal("wrote through a mismatched target")
	}
	write := exchange{"issueUpdate", map[string]any{"id": issue, "input": map[string]any{"description": ""}}, `{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + issue + `"}}}}`}
	u.pending = []exchange{check, write}
	out = call("editor", lin.UpdateIssueMethod, edit)
	var receipt struct{ ID string }
	if json.Unmarshal(out.Result, &receipt) != nil || receipt.ID != issue {
		t.Fatal(out.Error, receipt)
	}
	write.response = `{"errors":[{"message":"private-error"}],"data":{"issueUpdate":{"success":true,"issue":{"id":"` + issue + `"}}}}`
	u.pending = []exchange{check, write}
	if call("editor", lin.UpdateIssueMethod, edit).Error == nil {
		t.Fatal("accepted partial GraphQL success")
	}
}
