package linear_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/linear"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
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
	case strings.Contains(q, "issueCreate"):
		data = map[string]any{"issueCreate": map[string]any{"issue": linearIssue("ENG-2")}}
	case strings.Contains(q, "issueUpdate"):
		issue := linearIssue("ENG-1")
		input := in.Variables["input"].(map[string]any)
		if input["stateId"] == "st-1" {
			issue["state"] = map[string]string{"name": "In Progress"}
		}
		if input["assigneeId"] == "u-bot" {
			issue["assignee"] = map[string]string{"name": "Ops Bot"}
		}
		if input["priority"] == float64(0) {
			issue["priorityLabel"] = "No priority"
		}
		if ids, _ := input["labelIds"].([]any); len(ids) > 0 {
			issue["labels"] = map[string]any{"nodes": []any{map[string]string{"name": "Bug"}}}
		}
		data = map[string]any{"issueUpdate": map[string]any{"issue": issue}}
	case strings.Contains(q, "users("):
		data = map[string]any{"users": map[string]any{"nodes": []any{map[string]any{"id": "u-1", "name": "Sam"}, map[string]any{"id": "u-2", "name": "Sam"}}}}
	case strings.Contains(q, "issueLabels"):
		data = map[string]any{"issueLabels": map[string]any{"nodes": []any{map[string]any{"id": "label-1", "name": "Bug"}}}}
	case strings.Contains(q, "workflowStates"):
		nodes := []any{map[string]any{"id": "st-1", "name": "In Progress"}}
		if f, _ := in.Variables["f"].(map[string]any); f["name"] != nil && !strings.EqualFold(f["name"].(map[string]any)["eqIgnoreCase"].(string), "in progress") {
			nodes = []any{}
		}
		data = map[string]any{"workflowStates": map[string]any{"nodes": nodes}}
	case strings.Contains(q, "issues("):
		data = map[string]any{"issues": map[string]any{"nodes": []any{linearIssue("ENG-1")}}}
	case strings.Contains(q, "nope"):
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": "Cannot query field \"nope\" on type \"Query\"."}}})
		return
	case strings.Contains(q, "teams"):
		data = map[string]any{"teams": map[string]any{"nodes": []any{map[string]any{"id": "team-1", "key": "ENG", "name": "Engineering", "first": in.Variables["first"], "states": map[string]any{"nodes": []any{map[string]string{"name": "Todo"}, map[string]string{"name": "In Progress"}}}}}}}
	case strings.Contains(q, "comments(last:"):
		data = map[string]any{"issue": map[string]any{"comments": map[string]any{"nodes": []any{map[string]string{"body": "Waiting for checks"}}}}}
	case strings.Contains(q, "issue("):
		data = map[string]any{"issue": linearIssue("ENG-1")}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func linearIssue(id string) map[string]any {
	return map[string]any{"id": "issue-uuid", "identifier": id, "title": "Flaky deploy", "url": "https://linear.app/acme/issue/" + id,
		"state": map[string]any{"name": "Todo"}, "team": map[string]any{"id": "team-1", "key": "ENG"}, "priorityLabel": "High", "updatedAt": "2026-12-16T11:42:00Z"}
}

func linearApp(t *testing.T) (*linear.Ext, *fakeLinear) {
	t.Helper()
	fl := &fakeLinear{}
	api := httptest.NewServer(fl)
	t.Cleanup(api.Close)
	return &linear.Ext{ClientID: "lin-cid", ClientSecret: "lin-cs", WebhookSecret: "app-hook", API: api.URL, TokenURL: api.URL + "/oauth/token"}, fl
}

func linearOrg(t *testing.T, more ...extensionapi.Extension) (*orgtest.Org, *fakeLinear, *orgtest.FakeMachine, pool.Client) {
	t.Helper()
	fl := &fakeLinear{}
	api := httptest.NewServer(fl)
	t.Cleanup(api.Close)
	o := orgtest.NewOrg(t, append([]extensionapi.Extension{&linear.Ext{API: api.URL}}, more...)...)
	laptop := &orgtest.FakeMachine{Name: "laptop", AgentList: []pool.Agent{orgtest.Agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.Join(laptop)
	orgtest.WaitFor(t, "the laptop's agents", func() bool { return len(o.Server.Agents("acme")) == 1 })
	if err := c.Post(context.Background(), "linear/install", map[string]string{"key": "lin_api_x"}, nil); err != nil {
		t.Fatal(err)
	}
	return o, fl, laptop, c
}

func commentWebhook(t *testing.T, baseURL, secret, id, body string) int {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"action": "create", "type": "Comment", "organizationId": "lin-org", "webhookTimestamp": time.Now().UnixMilli(),
		"actor": map[string]any{"name": "Sam"}, "data": map[string]any{"id": id, "body": body, "issueId": "issue-uuid"}})
	req, _ := http.NewRequest("POST", baseURL+"/v1/linear/events", bytes.NewReader(raw))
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
	commentWebhook(t, o.Srv.URL, fl.secret, "c-1", fl.comments[0])
	if code := commentWebhook(t, o.Srv.URL, fl.secret, "c-9", "us-east-1, please"); code != http.StatusOK {
		t.Fatalf("webhook status %d", code)
	}
	orgtest.WaitFor(t, "the reply to reach the agent", func() bool { return laptop.SentCount() == 1 })
	time.Sleep(100 * time.Millisecond)
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	if len(laptop.Sent) != 1 || !strings.Contains(laptop.Sent[0].Text, "us-east-1") || !strings.Contains(laptop.Sent[0].Text, "linear:ENG-1") || laptop.Sent[0].From != "Sam on Linear" {
		t.Fatalf("agent got %+v", laptop.Sent)
	}
}

func TestALinearCommentCarriesTheOrgsStyleToAllButAHire(t *testing.T) {
	o, fl, laptop, c := linearOrg(t, orgtest.NewAgents(t, "", ""))
	ctx := context.Background()
	var st hires.Status
	if err := c.Post(ctx, "agents/create", hires.Settings{Name: "ops", Key: "sk-ant-right", Allow: []string{"message_linear"}}, &st); err != nil {
		t.Fatal(err)
	}
	orgtest.WaitFor(t, "ops online", func() bool {
		return slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	ops := st.Agent
	if _, err := c.Send(ctx, pool.SendRequest{To: "linear:ENG-1", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: `call message_linear {"issue":"ENG-1","text":"Which zone?"}`, Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	orgtest.WaitFor(t, "the hire's comment", func() bool {
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return len(fl.comments) == 2
	})
	style := "Two sentences. No headers."
	if err := c.Post(ctx, "style", pool.StyleRequest{Text: &style}, nil); err != nil {
		t.Fatal(err)
	}
	if code := commentWebhook(t, o.Srv.URL, fl.secret, "c-9", "us-east-1, please"); code != http.StatusOK {
		t.Fatalf("webhook status %d", code)
	}
	if got := orgtest.Said(t, c, ops, "Linear comment from Sam"); !strings.Contains(got, "us-east-1, please") || strings.Contains(got, pool.StyleNote(style)) {
		t.Fatalf("the hire got %q, want the comment without the org's style", got)
	}
	orgtest.WaitFor(t, "the comment to reach the laptop's agent", func() bool {
		laptop.Mu.Lock()
		defer laptop.Mu.Unlock()
		return slices.ContainsFunc(laptop.Sent, func(s pool.LocalSend) bool { return strings.Contains(s.Text, "us-east-1, please") })
	})
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	for _, s := range laptop.Sent {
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
	if code := commentWebhook(t, o.Srv.URL, "wrong-secret", "c-9", "do something"); code != http.StatusUnauthorized {
		t.Fatalf("unsigned webhook: status %d, want 401", code)
	}
	if laptop.SentCount() != 0 {
		t.Fatal("an unsigned webhook reached the agent")
	}
}

func TestAModWithOnlyLinearCanComment(t *testing.T) {
	o, fl, _, _ := linearOrg(t)
	if w := o.Server.ModSendForTest("acme", []string{"linear"}, `{"to":"linear:ENG-1","text":"nightly report"}`); w.Code != http.StatusOK {
		t.Fatalf("a linear-only mod commenting: %d %s", w.Code, w.Body)
	}
	if len(fl.comments) != 1 {
		t.Fatal("nothing was commented")
	}
	if w := o.Server.ModSendForTest("acme", []string{"other"}, `{"to":"linear:ENG-1","text":"hi"}`); w.Code != http.StatusForbidden {
		t.Fatalf("an unauthorized mod commenting on Linear: %d, want 403", w.Code)
	}
}

func TestAnAdminConnectsLinearByApprovingTheApp(t *testing.T) {
	fl := &fakeLinear{}
	api := httptest.NewServer(fl)
	t.Cleanup(api.Close)
	ext := &linear.Ext{ClientID: "lin-cid", ClientSecret: "lin-cs", WebhookSecret: "app-hook", API: api.URL, TokenURL: api.URL + "/oauth/token"}
	o := orgtest.NewOrg(t, ext)
	laptop := &orgtest.FakeMachine{Name: "laptop", AgentList: []pool.Agent{orgtest.Agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.Join(laptop)
	orgtest.WaitFor(t, "the laptop's agents", func() bool { return len(o.Server.Agents("acme")) == 1 })

	var start struct{ URL string }
	if err := c.Post(context.Background(), "linear/install", map[string]string{}, &start); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(start.URL)
	if u.Host != "linear.app" || u.Query().Get("actor") != "app" {
		t.Fatalf("install link %s, want Linear's approval page acting as the app", start.URL)
	}
	if code, _ := orgtest.Get(t, o.Srv.URL+"/v1/linear/oauth?code=c1&state=x"+url.QueryEscape(u.Query().Get("state"))); code != http.StatusBadRequest {
		t.Fatalf("tampered state: %d, want 400", code)
	}
	if code, page := orgtest.Get(t, o.Srv.URL+"/v1/linear/oauth?code=c1&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("callback %d: %s", code, page)
	}

	if _, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	fl.mu.Lock()
	lastAuth := fl.auth[len(fl.auth)-1]
	fl.mu.Unlock()
	if lastAuth != "Bearer tok-1" {
		t.Fatalf("commented with %q, want the app's token", lastAuth)
	}
	commentWebhook(t, o.Srv.URL, "app-hook", "c-9", "us-east-1")
	orgtest.WaitFor(t, "the reply to reach the agent", func() bool { return laptop.SentCount() == 1 })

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

func TestAnOwnerConnectsLinearFromTheConsoleInOneClick(t *testing.T) {
	ext, fl := linearApp(t)
	o, p := orgtest.NewAccounts(t, ext)
	base := o.Srv.URL
	console := strings.Replace(base, "127.0.0.1", "localhost", 1)
	o.Server.ConsoleURL = console
	callback := base + "/v1/linear/oauth"
	signIn := func(who string) *orgtest.Browser {
		b := orgtest.NewBrowser(t, console)
		p.Seat(map[string]logintest.Person{"ada": orgtest.Ada, "bob": orgtest.Bob}[who])
		if at := b.SignIn("github", "/"); at.Fragment != "" || b.Me().User == nil {
			t.Fatalf("%s signing in: %s", who, at)
		}
		return b
	}
	a, b := signIn("ada"), signIn("bob")
	if code := a.Call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("create lab: %d", code)
	}
	var inv struct{ URL string }
	a.Call("POST", "people/invite?org=lab", true, nil, &inv)
	if code := b.Call("POST", "join/"+path.Base(inv.URL), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Bob joining lab: %d", code)
	}

	if i := orgtest.Integration(t, a, "lab", "linear"); i.Connected || !i.Connect {
		t.Fatalf("Linear before: %+v, want one click away", i)
	}
	if code, _ := orgtest.ClickConnect(t, b, "lab", "linear"); code != http.StatusForbidden {
		t.Fatalf("a member clicking Connect: %d", code)
	}
	code, at := orgtest.ClickConnect(t, a, "lab", "linear")
	q := at.Query()
	if code != http.StatusOK || at.Host != "linear.app" || q.Get("actor") != "app" || q.Get("redirect_uri") != callback || !strings.HasPrefix(q.Get("state"), orgserver.ConnectStatePrefix) {
		t.Fatalf("Connect: %d %s, want Linear's consent screen acting as the app", code, at)
	}
	state := q.Get("state")
	if strings.ContainsAny(state, "+/= ") {
		t.Fatalf("state %q has characters a query string changes", state)
	}
	approved := url.Values{"code": {"c1"}, "state": {state}}

	if end := orgtest.ProviderReturns(t, b, callback, approved); end.Fragment != "connections/linear=expired" {
		t.Fatalf("Bob opening Ada's approval: ended at %s", end)
	}
	if end := orgtest.ProviderReturns(t, orgtest.NewBrowser(t, console), callback, approved); end.Fragment != "connections/linear=expired" {
		t.Fatalf("a stranger opening Ada's approval: ended at %s", end)
	}
	if len(fl.grants) != 0 {
		t.Fatalf("a code was traded for a browser that did not start it: %v", fl.grants)
	}
	end := orgtest.ProviderReturns(t, a, callback, approved)
	if end.String() != console+"/?org=lab#connections/linear=connected" {
		t.Fatalf("Ada back from Linear at %s, want lab's Connections page on the console", end)
	}
	i := orgtest.Integration(t, a, "lab", "linear")
	if !i.Connected || i.Detail != "Acme · as Ops Bot" || i.Connect {
		t.Fatalf("Linear after: %+v", i)
	}
	if want := []extensionapi.Fact{{Label: "Workspace", Value: "Acme"}, {Label: "Comments As", Value: "Ops Bot"}}; !slices.Equal(i.Facts, want) || i.By != "Ada Lovelace" || i.Since.IsZero() {
		t.Fatalf("Linear's facts: %+v by %q since %v, want %+v by Ada", i.Facts, i.By, i.Since, want)
	}
	if got := orgtest.Logged(t, a, "lab", orgserver.EventConnected); len(got) != 1 || got[0] != "connection.added | Ada Lovelace | Linear | Acme" {
		t.Fatalf("activity: %q", got)
	}
	if end := orgtest.ProviderReturns(t, a, callback, approved); end.Fragment != "connections/linear=expired" || len(fl.grants) != 1 {
		t.Fatalf("the approval used again: %s, grants %v", end, fl.grants)
	}

	_, at = orgtest.ClickConnect(t, a, "lab", "linear")
	if end := orgtest.ProviderReturns(t, a, callback, url.Values{"error": {"access_denied"}, "state": {at.Query().Get("state")}}); end.Fragment != "connections/linear=cancelled" {
		t.Fatalf("a cancelled approval: %s", end)
	}
}

func TestWithoutALinearAppTheConsoleShowsTheCommand(t *testing.T) {
	o, p := orgtest.NewAccounts(t, &linear.Ext{})
	a, _ := orgtest.SignInAs(t, o, p, orgtest.Ada)
	a.Call("POST", "orgs", true, map[string]string{"name": "lab"}, nil)
	if i := orgtest.Integration(t, a, "lab", "linear"); i.Connect || i.Setup != "cdrop linear install" {
		t.Fatalf("Linear: %+v, want the command that asks for an API key", i)
	}
	if code, _ := orgtest.ClickConnect(t, a, "lab", "linear"); code != http.StatusBadRequest {
		t.Fatalf("Connect with no Linear app: %d", code)
	}
}

func TestOnATailnetTheApprovalComesBackOnlyToTheDeviceThatStartedIt(t *testing.T) {
	ext, _ := linearApp(t)
	f := orgtest.NewTailnet(t, ext)
	f.Start(orgtest.AdaLaptop, "lab", "laptop")
	a := f.Console(orgtest.AdaLaptop)
	code, at := orgtest.ClickConnect(t, a, "lab", "linear")
	if code != http.StatusOK || at.Host != "linear.app" {
		t.Fatalf("Connect on a tailnet: %d %s", code, at)
	}
	approved := url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}
	callback := f.Srv.URL + "/v1/linear/oauth"
	for _, other := range []*orgtest.Browser{f.Console(orgtest.BobLaptop), f.Console(orgtest.AdaDevbox)} {
		if end := orgtest.ProviderReturns(t, other, callback, approved); end.Fragment != "connections/linear=expired" {
			t.Fatalf("another device finishing Ada's approval: %s", end)
		}
	}
	if end := orgtest.ProviderReturns(t, a, callback, approved); end.Fragment != "connections/linear=connected" {
		t.Fatalf("Ada's laptop finishing it: %s", end)
	}
	if !f.Logged(a, "lab", orgserver.EventConnected, "Ada Lovelace", "Linear") {
		t.Fatal("the log does not say Ada connected Linear")
	}
}

func TestLinearPublicWebhookRouteOnlyOnPublicHandler(t *testing.T) {
	o, fl, laptop, c := linearOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	public := httptest.NewServer(o.Server.PublicHandler())
	t.Cleanup(public.Close)
	if code := commentWebhook(t, public.URL, fl.secret, "c-9", "us-east-1, please"); code != http.StatusOK {
		t.Fatalf("Linear's webhook on public handler: status %d", code)
	}
	orgtest.WaitFor(t, "the reply to reach the agent", func() bool { return laptop.SentCount() == 1 })
}

// TestPreMoveBundledLinearStateUnchanged writes a pre-move bundled SQLite row into extension_state
// and extension_keys sealed with CONTEXT_DROP_TOKEN_KEY, then boots a server with the moved Linear
// extension and verifies it reads status and calls Linear with the exact sealed API key.
func TestPreMoveBundledLinearStateUnchanged(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "orgs.db")
	const sealKey = "prod-token-key-fixture"

	store, err := orgserver.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey(sealKey)
	token, err := store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	sealedKey, err := store.Seal("lin_api_pre_move")
	if err != nil {
		t.Fatal(err)
	}
	fixtureJSON := map[string]any{
		"installs": []any{map[string]any{
			"org":        "acme",
			"linear_org": "lin-org",
			"name":       "Acme PreMove",
			"user_id":    "u-bot",
			"user_name":  "Ops Bot",
			"key_sealed": sealedKey,
		}},
	}
	rawFixture, _ := json.Marshal(fixtureJSON)
	if _, err := store.DB().Exec(`INSERT INTO extension_state (name, org, data) VALUES (?, ?, ?)`, "linear", "acme", string(rawFixture)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO extension_keys (name, key, org) VALUES (?, ?, ?)`, "linear", "lin-org", "acme"); err != nil {
		t.Fatal(err)
	}
	store.Close()

	fl := &fakeLinear{}
	api := httptest.NewServer(fl)
	t.Cleanup(api.Close)

	reopened, err := orgserver.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetSealKey(sealKey)

	ext := &linear.Ext{API: api.URL}
	s := orgserver.New(reopened, "", nil)
	s.Extensions = append(s.Extensions, ext)
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	m, err := pool.Join(context.Background(), nil, srv.URL, token, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	c := pool.Client{Membership: m}
	var st linear.Status
	if err := c.Post(context.Background(), "linear/status", struct{}{}, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Installed || st.Workspace != "Acme PreMove" {
		t.Fatalf("status from pre-move state = %+v, want Installed=true Workspace=Acme PreMove", st)
	}
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "linear:ENG-1", Text: "hello from moved ext"}); err != nil {
		t.Fatal(err)
	}
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if len(fl.auth) == 0 || fl.auth[len(fl.auth)-1] != "lin_api_pre_move" {
		t.Fatalf("Linear auth = %v, want lin_api_pre_move", fl.auth)
	}
}

func TestHireLinearTickets(t *testing.T) {
	o, fl, _, c := linearOrg(t, orgtest.NewAgents(t, "", ""))
	ctx := context.Background()
	start := func(settings hires.Settings) string {
		t.Helper()
		settings.Key = "sk-ant-right"
		var st hires.Status
		if err := c.Post(ctx, "agents/create", settings, &st); err != nil {
			t.Fatal(err)
		}
		orgtest.WaitFor(t, settings.Name+" online", func() bool {
			return slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
		})
		return st.Agent
	}
	call := func(agent, command, want string) {
		t.Helper()
		if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: command, Agent: "cc-00000001"}); err != nil {
			t.Fatal(err)
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(command, "force "), "call "), " ")
		got := orgtest.Said(t, c, agent, "tool "+name+":")
		if !strings.Contains(got, want) {
			t.Fatalf("%s: %s", command, got)
		}
		t.Log(command, got)
	}
	reader := start(hires.Settings{Name: "reader", Deny: []string{"linear_issue"}})
	writer := start(hires.Settings{Name: "writer", Allow: []string{"linear_create_issue", "linear_update_issue", "linear_teams", "linear_issues"}})
	create := `call linear_create_issue {"team":"ENG","title":"Flaky deploy"}`
	update := `call linear_update_issue {"id":"ENG-1","assignee":"me","state":"In Progress","labels":["Bug"],"priority":2}`
	fl.mu.Lock()
	before := len(fl.vars)
	fl.mu.Unlock()
	call(reader, `force call linear_teams {}`, "you were not given linear_teams")
	call(reader, `force call linear_issues {}`, "you were not given linear_issues")
	call(reader, `force call message_linear {"issue":"ENG-1","text":"hi"}`, "you were not given message_linear")
	call(reader, create, "no such tool")
	call(reader, "force "+update, "you were not given linear_update_issue")
	call(reader, `force call linear_issue {"id":"ENG-1"}`, "you were not given linear_issue")
	call(writer, `force call linear_api {"query":"query { viewer { id } }"}`, "you were not given linear_api")
	fl.mu.Lock()
	after := len(fl.vars)
	fl.mu.Unlock()
	if after != before {
		t.Fatal("denied call reached Linear")
	}
	call(writer, `call linear_teams {}`, "Engineering")
	call(writer, `call linear_issues {"query":"deploy"}`, "ENG-1")
	call(reader, `call read_linear {"issue":"ENG-1"}`, "Waiting for checks")
	call(writer, `call linear_issue {"id":"ENG-1"}`, "Flaky deploy")
	call(writer, create, "https://linear.app/acme/issue/ENG-2")
	call(writer, update, "https://linear.app/acme/issue/ENG-1")
	fl.mu.Lock()
	in := fl.vars[len(fl.vars)-1]["input"].(map[string]any)
	fl.mu.Unlock()
	if in["assigneeId"] != "u-bot" || in["stateId"] != "st-1" || in["priority"] != float64(2) || in["labelIds"].([]any)[0] != "label-1" {
		t.Fatalf("update: %v", in)
	}
	if err := c.Post(ctx, "linear/uninstall", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	call(writer, `force call read_linear {"issue":"ENG-1"}`, "you were not given read_linear")
}
