package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/linear"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/pool"
)

// fakeLinear is the slice of Linear's GraphQL API the extension uses.
type fakeLinear struct {
	mu       sync.Mutex
	comments []string
	secret   string
	auth     []string         // the Authorization header of each GraphQL call
	grants   []string         // the grant type of each token request
	vars     []map[string]any // the variables of each GraphQL call
}

func (f *fakeLinear) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/oauth/token" {
		_ = r.ParseForm()
		f.mu.Lock()
		f.grants = append(f.grants, r.PostForm.Get("grant_type"))
		n := len(f.grants)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-" + string(rune('0'+n)), "refresh_token": "ref", "expires_in": 86399})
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
	f.mu.Unlock()
	var data any
	switch q := in.Query; {
	case strings.Contains(q, "viewer"):
		data = map[string]any{"viewer": map[string]any{"id": "u-bot", "name": "Ops Bot"}, "organization": map[string]any{"id": "lin-org", "name": "Acme"}}
	case strings.Contains(q, "webhookCreate"):
		input := in.Variables["input"].(map[string]any)
		f.mu.Lock()
		f.secret = input["secret"].(string)
		f.mu.Unlock()
		data = map[string]any{"webhookCreate": map[string]any{"success": true, "webhook": map[string]any{"id": "hook-1"}}}
	case strings.Contains(q, "commentCreate"):
		input := in.Variables["input"].(map[string]any)
		f.mu.Lock()
		f.comments = append(f.comments, input["body"].(string))
		n := len(f.comments)
		f.mu.Unlock()
		data = map[string]any{"commentCreate": map[string]any{"success": true, "comment": map[string]any{"id": "c-" + string(rune('0'+n)), "url": "https://linear.app/x"}}}
	case strings.Contains(q, "issueCreate"), strings.Contains(q, "issueUpdate"):
		data = map[string]any{"issueCreate": map[string]any{"issue": linearIssue("ENG-2")}, "issueUpdate": map[string]any{"issue": linearIssue("ENG-1")}}
	case strings.Contains(q, "users("):
		data = map[string]any{"users": map[string]any{"nodes": []any{map[string]any{"id": "u-1", "name": "Sam"}, map[string]any{"id": "u-2", "name": "Sam"}}}}
	case strings.Contains(q, "issueLabels"):
		data = map[string]any{"issueLabels": map[string]any{"nodes": []any{map[string]any{"id": "label-1", "name": "Bug"}}}}
	case strings.Contains(q, "workflowStates"):
		nodes := []any{map[string]any{"id": "st-1", "name": "In Progress"}}
		if f, _ := in.Variables["f"].(map[string]any); f["name"] != nil && f["name"].(map[string]any)["eqIgnoreCase"] != "in progress" {
			nodes = []any{} // asked for a name Linear has no state by
		}
		data = map[string]any{"workflowStates": map[string]any{"nodes": nodes}}
	case strings.Contains(q, "issues("):
		data = map[string]any{"issues": map[string]any{"nodes": []any{linearIssue("ENG-1")}}}
	case strings.Contains(q, "nope"):
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": "Cannot query field \"nope\" on type \"Query\"."}}})
		return
	case strings.Contains(q, "teams"):
		data = map[string]any{"teams": map[string]any{"nodes": []any{map[string]any{"id": "team-1", "key": "ENG", "name": "Engineering", "first": in.Variables["first"]}}}}
	case strings.Contains(q, "issue("):
		data = map[string]any{"issue": linearIssue("ENG-1")}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func linearIssue(id string) map[string]any {
	return map[string]any{"id": "issue-uuid", "identifier": id, "title": "Flaky deploy", "url": "https://linear.app/acme/issue/" + id,
		"state": map[string]any{"name": "Todo"}, "team": map[string]any{"id": "team-1", "key": "ENG"}, "priorityLabel": "High"}
}

// linearOrg is an org connected to a fake Linear workspace, with one laptop agent, and the other extensions
// given.
func linearOrg(t *testing.T, more ...extensions.Extension) (*org, *fakeLinear, *fakeMachine, pool.Client) {
	t.Helper()
	fl := &fakeLinear{}
	api := httptest.NewServer(fl)
	t.Cleanup(api.Close)
	o := newOrg(t, append([]extensions.Extension{&linear.Ext{API: api.URL}}, more...)...)
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.server.agents("acme")) == 1 })
	if err := c.Post(context.Background(), "linear/install", map[string]string{"key": "lin_api_x"}, nil); err != nil {
		t.Fatal(err)
	}
	return o, fl, laptop, c
}

// comment delivers a signed comment webhook and returns the status.
func (o *org) comment(t *testing.T, secret, id, body string) int {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"action": "create", "type": "Comment", "organizationId": "lin-org", "webhookTimestamp": time.Now().UnixMilli(),
		"actor": map[string]any{"name": "Sam"}, "data": map[string]any{"id": id, "body": body, "issueId": "issue-uuid"}})
	req, _ := http.NewRequest("POST", o.srv.URL+"/v1/linear/events", bytes.NewReader(raw))
	for k, v := range linear.Sign(secret, raw) {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestAgentCommentsOnAnIssueAndAPersonsReplyComesBack(t *testing.T) {
	o, fl, laptop, c := linearOrg(t)
	out, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "Which region?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Results[0].ID != "linear:ENG-1" || len(fl.comments) != 1 || !strings.Contains(fl.comments[0], "laptop/cc-00000001") {
		t.Fatalf("sent %+v, comments %q", out.Results, fl.comments)
	}
	// The agent's own comment, echoed back by the webhook, never reaches it.
	o.comment(t, fl.secret, "c-1", fl.comments[0])
	if code := o.comment(t, fl.secret, "c-9", "us-east-1, please"); code != http.StatusOK {
		t.Fatalf("webhook status %d", code)
	}
	waitFor(t, "the reply to reach the agent", func() bool { return laptop.sentCount() == 1 })
	time.Sleep(100 * time.Millisecond)
	laptop.mu.Lock()
	defer laptop.mu.Unlock()
	if len(laptop.sent) != 1 || !strings.Contains(laptop.sent[0].Text, "us-east-1") || !strings.Contains(laptop.sent[0].Text, "linear:ENG-1") || laptop.sent[0].From != "Sam on Linear" {
		t.Fatalf("agent got %+v", laptop.sent)
	}
}

// A person's comment reaches an agent on a machine with the org's style under it, and a persistent agent, which
// has instructions of its own for how to write, as they wrote it.
func TestALinearCommentCarriesTheOrgsStyleToAllButAPersistentAgent(t *testing.T) {
	o, fl, laptop, c := linearOrg(t, newAgents(t, ""))
	staff := &staffed{org: o, laptop: laptop, c: c}
	ops := staff.ops(t)
	ctx := context.Background()
	if _, err := c.Send(ctx, pool.SendRequest{To: "linear:ENG-1", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: `call message_linear {"issue":"ENG-1","text":"Which zone?"}`, Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the persistent agent's comment", func() bool {
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return len(fl.comments) == 2
	})
	style := "Two sentences. No headers."
	if err := c.Post(ctx, "style", pool.StyleRequest{Text: &style}, nil); err != nil {
		t.Fatal(err)
	}
	if code := o.comment(t, fl.secret, "c-9", "us-east-1, please"); code != http.StatusOK {
		t.Fatalf("webhook status %d", code)
	}
	if got := said(t, c, ops, "Linear comment from Sam"); !strings.Contains(got, "us-east-1, please") || strings.Contains(got, pool.StyleNote(style)) {
		t.Fatalf("the persistent agent got %q, want the comment without the org's style", got)
	}
	waitFor(t, "the comment to reach the laptop's agent", func() bool {
		laptop.mu.Lock()
		defer laptop.mu.Unlock()
		return slices.ContainsFunc(laptop.sent, func(s pool.LocalSend) bool { return strings.Contains(s.Text, "us-east-1, please") })
	})
	laptop.mu.Lock()
	defer laptop.mu.Unlock()
	for _, s := range laptop.sent {
		if strings.Contains(s.Text, "us-east-1, please") && !strings.HasSuffix(s.Text, pool.StyleNote(style)) {
			t.Fatalf("the laptop's agent got %q, want the org's style under it", s.Text)
		}
	}
}

func TestAgentsRunAnyLinearQuery(t *testing.T) {
	_, _, _, c := linearOrg(t)
	var out struct {
		Teams struct {
			Nodes []struct {
				Key   string
				First float64
			}
		}
	}
	err := c.Post(context.Background(), "linear/api", linear.APIRequest{Query: "query($first: Int) { teams(first: $first) { nodes { key } } }",
		Variables: map[string]any{"first": 5}}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Teams.Nodes) != 1 || out.Teams.Nodes[0].Key != "ENG" || out.Teams.Nodes[0].First != 5 {
		t.Fatalf("got %+v, want Linear's data with the variables passed on", out)
	}
	// Linear's own error comes back as it said it.
	err = c.Post(context.Background(), "linear/api", linear.APIRequest{Query: "query { nope }"}, nil)
	if err == nil || !strings.Contains(err.Error(), `Cannot query field "nope"`) {
		t.Fatalf("err %v, want Linear's message", err)
	}
}

func TestLinearToolsTakeNamesAndSendIDs(t *testing.T) {
	_, fl, _, c := linearOrg(t)
	ctx := context.Background()
	lastInput := func() map[string]any {
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return fl.vars[len(fl.vars)-1]["input"].(map[string]any)
	}
	var list []linear.IssueInfo
	if err := c.Post(ctx, "linear/issues", linear.IssueFilter{Team: "eng", Assignee: "me"}, &list); err != nil {
		t.Fatal(err)
	}
	filter := fl.vars[len(fl.vars)-1]["filter"].(map[string]any)
	if len(list) != 1 || list[0].Identifier != "ENG-1" || list[0].State != "Todo" || list[0].Priority != "High" || filter["assignee"] == nil || filter["team"] == nil {
		t.Fatalf("list %+v with filter %v", list, filter)
	}

	title, who, labels := "Fix it", "me", []string{"bug"}
	var made linear.IssueInfo
	if err := c.Post(ctx, "linear/issues/create", linear.IssueInput{Team: "ENG", Title: &title, Assignee: &who, Labels: &labels}, &made); err != nil {
		t.Fatal(err)
	}
	in := lastInput()
	if made.Identifier != "ENG-2" || in["teamId"] != "team-1" || in["assigneeId"] != "u-bot" || in["labelIds"].([]any)[0] != "label-1" || in["title"] != "Fix it" {
		t.Fatalf("made %+v from input %v", made, in)
	}

	state := "in progress"
	if err := c.Post(ctx, "linear/issues/update", linear.UpdateRequest{ID: "ENG-1", IssueInput: linear.IssueInput{State: &state}}, nil); err != nil {
		t.Fatal(err)
	}
	if in := lastInput(); in["stateId"] != "st-1" || fl.vars[len(fl.vars)-1]["id"] != "issue-uuid" {
		t.Fatalf("update sent %v", fl.vars[len(fl.vars)-1])
	}
	nope := "Nonexistent"
	err := c.Post(ctx, "linear/issues/update", linear.UpdateRequest{ID: "ENG-1", IssueInput: linear.IssueInput{State: &nope}}, nil)
	if err == nil || !strings.Contains(err.Error(), "In Progress") {
		t.Fatalf("err %v, want the states to choose from", err)
	}
	sam := "sam"
	err = c.Post(ctx, "linear/issues/update", linear.UpdateRequest{ID: "ENG-1", IssueInput: linear.IssueInput{Assignee: &sam}}, nil)
	if err == nil || !strings.Contains(err.Error(), "more than one") {
		t.Fatalf("err %v, want two people called Sam refused, not one picked", err)
	}
	// A comment made through the passthrough would come back to the agent as a person's reply.
	err = c.Post(ctx, "linear/api", linear.APIRequest{Query: `mutation { commentCreate(input: {issueId: "x", body: "hi"}) { success } }`}, nil)
	if err == nil || !strings.Contains(err.Error(), "send linear:") {
		t.Fatalf("err %v, want a comment through linear/api sent to send", err)
	}
	if err := c.Post(ctx, "linear/issues/create", linear.IssueInput{Team: "ENG"}, nil); err == nil {
		t.Fatal("an issue with no title was created")
	}
}

func TestLinearWebhooksNeedTheirSignature(t *testing.T) {
	o, _, laptop, c := linearOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "hi", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if code := o.comment(t, "wrong-secret", "c-9", "do something"); code != http.StatusUnauthorized {
		t.Fatalf("unsigned webhook: status %d, want 401", code)
	}
	if laptop.sentCount() != 0 {
		t.Fatal("an unsigned webhook reached the agent")
	}
}

func TestAModWithOnlyLinearCanComment(t *testing.T) {
	o, fl, _, _ := linearOrg(t)
	if w := modSend(o, []string{"linear"}, `{"to":"linear:ENG-1","text":"nightly report"}`); w.Code != http.StatusOK {
		t.Fatalf("a linear-only mod commenting: %d %s", w.Code, w.Body)
	}
	if len(fl.comments) != 1 {
		t.Fatal("nothing was commented")
	}
	if w := modSend(o, []string{"slack"}, `{"to":"linear:ENG-1","text":"hi"}`); w.Code != http.StatusForbidden {
		t.Fatalf("a slack-only mod commenting on Linear: %d, want 403", w.Code)
	}
}

// TestSlackStateFromBeforeExtensionsStillWorks opens an org file in the shape the server wrote before
// Slack became an extension, and checks Slack still knows the org's workspace and people.
func TestSlackStateFromBeforeExtensionsStillWorks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orgs.json")
	sealer, _ := OpenStore(filepath.Join(t.TempDir(), "x.json"))
	sealer.SetSealKey("token-key")
	sealed, err := sealer.Seal("xoxb-old")
	if err != nil {
		t.Fatal(err)
	}
	old := map[string]any{
		"orgs":           []any{map[string]any{"id": "acme", "join_token_hash": "h"}},
		"machines":       []any{},
		"slack_installs": []any{map[string]any{"org": "acme", "team_id": "T1", "team_name": "Acme", "bot_user_id": "U0000BOT", "token_sealed": sealed}},
		"slack_members":  []any{map[string]any{"org": "acme", "user_id": "U0000ALX", "name": "Alex"}},
		"slack_routes":   []any{map[string]any{"org": "acme", "channel": "D1", "agents": []string{"laptop/cc-00000001"}, "at": time.Now()}},
	}
	raw, _ := json.Marshal(old)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey("token-key")
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s := New(store, "", nil)
	s.Extensions = append(s.Extensions, ext)
	s.Register(http.NewServeMux())
	if m, ok := ext.Member("acme", "U0000ALX"); !ok || m.Name != "Alex" {
		t.Fatalf("member %+v %v, want Alex carried over", m, ok)
	}
	if !store.HasOrg("acme") {
		t.Fatal("org lost")
	}
	// The JSON file is set aside, so a restart opens the database alone and finds the same state.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("old file still in place: %v", err)
	}
	store.Close()
	again, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	again.SetSealKey("token-key")
	ext2 := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s2 := New(again, "", nil)
	s2.Extensions = append(s2.Extensions, ext2)
	s2.Register(http.NewServeMux())
	if m, ok := ext2.Member("acme", "U0000ALX"); !ok || m.Name != "Alex" || len(again.Orgs()) != 1 {
		t.Fatalf("after restart: member %+v %v, orgs %v", m, ok, again.Orgs())
	}
}

// TestEachOrgsExtensionStateIsSavedApart checks that one org's change writes only its own row, and
// that a restart brings every org's state back.
func TestEachOrgsExtensionStateIsSavedApart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orgs.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey("k")
	for _, id := range []string{"acme", "beta"} {
		if _, err := store.CreateOrg(id); err != nil {
			t.Fatal(err)
		}
	}
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s := New(store, "", nil)
	s.Extensions = append(s.Extensions, ext)
	s.Register(http.NewServeMux())
	for i, id := range []string{"acme", "beta"} {
		if err := ext.Connect(slack.Workspace{Org: id, TeamID: "T" + id, TeamName: id}, "xoxb-"+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	rows := map[string]string{}
	if err := store.EachExtension("slack", func(org string, data json.RawMessage) error { rows[org] = string(data); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || strings.Contains(rows["acme"], "Tbeta") || strings.Contains(rows["beta"], "Tacme") {
		t.Fatalf("rows %v", rows)
	}
	store.Close()
	again, _ := OpenStore(path)
	again.SetSealKey("k")
	ext2 := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s2 := New(again, "", nil)
	s2.Extensions = append(s2.Extensions, ext2)
	s2.Register(http.NewServeMux())
	if err := ext2.Connect(slack.Workspace{Org: "beta", TeamID: "Tacme", TeamName: "x"}, "xoxb-z"); err == nil {
		t.Fatal("after restart, beta took acme's workspace")
	}
}

func TestAnAdminConnectsLinearByApprovingTheApp(t *testing.T) {
	fl := &fakeLinear{}
	api := httptest.NewServer(fl)
	t.Cleanup(api.Close)
	ext := &linear.Ext{ClientID: "lin-cid", ClientSecret: "lin-cs", WebhookSecret: "app-hook", API: api.URL, TokenURL: api.URL + "/oauth/token"}
	o := newOrg(t, ext)
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.server.agents("acme")) == 1 })

	var start struct{ URL string }
	if err := c.Post(context.Background(), "linear/install", map[string]string{}, &start); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(start.URL)
	if u.Host != "linear.app" || u.Query().Get("actor") != "app" {
		t.Fatalf("install link %s, want Linear's approval page acting as the app", start.URL)
	}
	if code, _ := get(t, o.srv.URL+"/v1/linear/oauth?code=c1&state=x"+url.QueryEscape(u.Query().Get("state"))); code != http.StatusBadRequest {
		t.Fatalf("tampered state: %d, want 400", code)
	}
	if code, page := get(t, o.srv.URL+"/v1/linear/oauth?code=c1&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("callback %d: %s", code, page)
	}

	// Agents comment with the app's token, and replies signed with the app's secret come back.
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	fl.mu.Lock()
	lastAuth := fl.auth[len(fl.auth)-1]
	fl.mu.Unlock()
	if lastAuth != "Bearer tok-1" {
		t.Fatalf("commented with %q, want the app's token", lastAuth)
	}
	o.comment(t, "app-hook", "c-9", "us-east-1")
	waitFor(t, "the reply to reach the agent", func() bool { return laptop.sentCount() == 1 })

	// A token about to expire is refreshed before the next call.
	ext.ExpireTokenForTest("acme")
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "Thanks", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if len(fl.grants) != 2 || fl.grants[1] != "refresh_token" || fl.auth[len(fl.auth)-1] != "Bearer tok-2" {
		t.Fatalf("grants %v, last auth %q: want a refresh and the new token", fl.grants, fl.auth[len(fl.auth)-1])
	}
}

func TestSnapshotCopiesTheDatabaseWhenItChanged(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateOrg("acme"); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "copy.db")
	if wrote, err := store.Snapshot(out, false); err != nil || !wrote {
		t.Fatalf("first snapshot: %v %v", wrote, err)
	}
	if wrote, _ := store.Snapshot(out, false); wrote {
		t.Fatal("snapshot with nothing changed")
	}
	copy, err := OpenStore(out)
	if err != nil {
		t.Fatal(err)
	}
	if !copy.HasOrg("acme") {
		t.Fatal("the copy lost the org")
	}
}
