package orgserver

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestAKeyAsksAgentsReadsTheirScreensAndListsPeople(t *testing.T) {
	l := newLab(t)
	box := &paneMachine{fakeMachine: &fakeMachine{name: "box"}}
	box.run(named("lead", "idle", agent("box", "cc-00000001", "/app", agentapi.RoleMain, "", "")))
	m, err := agentapi.Join(t.Context(), nil, l.srv.URL, l.invite(l.ada), "box")
	if err != nil {
		t.Fatal(err)
	}
	go local.Daemon{Membership: m, Local: local.Shared{Local: box, All: true, Machine: "box", Accept: agentapi.AcceptMine}, Accept: agentapi.AcceptMine, ScanEvery: 20 * time.Millisecond}.Run(t.Context())
	see, message := l.makeKeyTo(l.ada, "see", canRead).Key, l.makeKeyTo(l.ada, "message", canMessage).Key
	path := "/v1/members/" + l.idOn(see, "box")

	var screen struct{ Screen string }
	if code, _ := l.get(see, path+"/screen?lines=20", &screen); code != http.StatusOK || screen.Screen != "screen of cc-00000001" {
		t.Errorf("screen: %d %q", code, screen.Screen)
	}
	for _, lines := range []string{"0", "201", "x"} {
		if code, _ := l.get(see, path+"/screen?lines="+lines, nil); code != http.StatusBadRequest {
			t.Errorf("lines=%s: %d", lines, code)
		}
	}

	ask := map[string]string{"question": "ready?"}
	status, out, _ := l.do(message, "POST", path+"/ask", ask)
	if answer, _ := out["answer"].(string); status != http.StatusOK || !strings.Contains(answer, "ready?") {
		t.Errorf("ask: %d %v", status, out)
	}
	if status, _, code := l.do(see, "POST", path+"/ask", ask); status != http.StatusForbidden || code != "not_allowed" {
		t.Errorf("a key that only sees asked: %d %s", status, code)
	}
	// A copy that answers reads files there, so the machine takes a question as it does a message.
	bobs := l.makeKeyTo(l.bob, "message", canMessage).Key
	if status, _, code := l.do(bobs, "POST", path+"/ask", ask); status != http.StatusForbidden || code != "not_allowed" {
		t.Errorf("Bob asked an agent on a machine that takes only Ada's: %d %s", status, code)
	}
	if status, _, _ := l.do(message, "POST", path+"/ask", map[string]string{"question": " "}); status != http.StatusBadRequest {
		t.Errorf("an empty question: %d", status)
	}

	people := l.members(see, "?kind=person")
	if len(people) < 2 {
		t.Fatalf("people: %+v", people)
	}
	for _, p := range people {
		if p.Person.You != (len(p.Person.Machines) == 1 && p.Person.Machines[0] == "box") || len(p.Can) != 0 {
			t.Errorf("person %+v", p)
		}
	}
}

func TestAMachineReadsEventsAndConversationsAndSendsOnce(t *testing.T) {
	l := newLab(t)
	desk := l.work(l.ada, "desk", agentapi.AcceptOrg)
	desk.say("cc-00000001", "first", "second", "third")
	laptop := &fakeMachine{name: "laptop"}
	laptop.run(named("me", "idle", agent("laptop", "cc-00000009", "/app", agentapi.RoleMain, "", "")))
	c := l.add(l.invite(l.ada), laptop, agentapi.AcceptOrg)
	ctx := context.Background()
	const there = "desk/cc-00000001"
	waitFor(t, "both machines", func() bool { list, _ := c.List(ctx, agentapi.Selector{}); return len(list) == 2 })

	var events agentapi.EventsResult
	if err := c.Post(ctx, "events", agentapi.LocalEvents{ID: there, Limit: 2}, &events); err != nil || len(events.Events) != 2 || events.Events[1].Text != "third" || !events.More {
		t.Fatalf("events: %+v, %v", events, err)
	}

	send := agentapi.SendRequest{Target: agentapi.Selector{ID: there}, Text: "go", Agent: "cc-00000009", IdempotencyKey: "k"}
	for i := range 2 {
		out, err := c.Send(ctx, send)
		if err != nil || out.Duplicate != (i == 1) {
			t.Fatalf("send %d: %+v, %v", i, out, err)
		}
	}
	if n := desk.sentCount(); n != 1 {
		t.Errorf("delivered %d times", n)
	}
	send.Text = "something else"
	if _, err := c.Send(ctx, send); code(err) != "conflict" {
		t.Errorf("another message under a used key: %v", err)
	}
	if _, err := c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{All: true}, Text: "go", IdempotencyKey: "k"}); code(err) != "bad_request" {
		t.Errorf("a key on a message to all: %v", err)
	}

	var talk agentapi.ConversationsResult
	if err := c.Post(ctx, "conversations", agentapi.ConversationsRequest{}, &talk); err != nil || len(talk.Conversations) != 1 ||
		talk.Conversations[0].Agents != [2]string{there, "laptop/cc-00000009"} {
		t.Fatalf("conversations: %+v, %v", talk, err)
	}
	if err := c.Post(ctx, "conversations", agentapi.ConversationsRequest{Since: time.Now().Add(time.Hour).UnixMilli()}, &talk); err != nil || len(talk.Conversations) != 0 {
		t.Fatalf("conversations from later: %+v, %v", talk, err)
	}
}

// apiCallFor names the API's call that does what a route of the console (/api) or of cdrop (/v1/{org}) does, where it
// is not one of consoleRoutes.
var apiCallFor = map[string]string{
	"GET /api/conversations":           "GET /v1/messages/graph",
	"GET /api/messages":                "GET /v1/messages",
	"POST /api/messages":               "POST /v1/messages",
	"POST /api/approvals/answer":       "POST /v1/approvals/{id}/answer",
	"POST /api/read":                   "GET /v1/members/{id}/events",
	"PUT /api/handle":                  "PATCH /v1/members/{id}",
	"PUT /api/groups/{name}":           "POST /v1/members",
	"DELETE /api/groups/{name}":        "DELETE /v1/members/{id}",
	"POST /api/people/{id}/role":       "PATCH /v1/members/{id}",
	"DELETE /api/people/{id}":          "DELETE /v1/members/{id}",
	"POST /api/people/invite":          "POST /v1/invites",
	"POST /api/invite":                 "POST /v1/invites",
	"POST /api/agents":                 "POST /v1/members",
	"PUT /api/agents/{name}":           "PATCH /v1/members/{id}",
	"POST /api/agents/{name}/rename":   "PATCH /v1/members/{id}",
	"DELETE /api/agents/{name}":        "DELETE /v1/members/{id}",
	"POST /api/agents/{name}/messages": "POST /v1/messages",
	"GET /api/links":                   "GET /v1/members/{id}/links",
	"POST /api/links":                  "POST /v1/members/{id}/links",
	"POST /api/links/{id}/test":        "POST /v1/members/{id}/links/{link}/test",
	"PUT /api/links/{id}/prefer":       "PUT /v1/members/{id}/links/{link}/prefer",
	"DELETE /api/links/{id}":           "DELETE /v1/members/{id}/links/{link}",

	"POST /v1/{org}/list":                              "GET /v1/members",
	"POST /v1/{org}/list/view":                         "GET /v1/members",
	"POST /v1/{org}/links":                             "POST /v1/members/{id}/links",
	"POST /v1/{org}/machines":                          "GET /v1/machines",
	"POST /v1/{org}/machines/remove":                   "DELETE /v1/machines/{name}",
	"POST /v1/{org}/read":                              "GET /v1/members/{id}/events",
	"POST /v1/{org}/events":                            "GET /v1/members/{id}/events",
	"POST /v1/{org}/peek":                              "GET /v1/members/{id}/screen",
	"POST /v1/{org}/send":                              "POST /v1/messages",
	"POST /v1/{org}/ask":                               "POST /v1/members/{id}/ask",
	"POST /v1/{org}/start":                             "POST /v1/members",
	"POST /v1/{org}/stop":                              "DELETE /v1/members/{id}",
	"POST /v1/{org}/conversations":                     "GET /v1/messages/graph",
	"POST /v1/{org}/invite":                            "POST /v1/invites",
	"POST /v1/{org}/mods":                              "GET /v1/mods",
	"POST /v1/{org}/mods/deploy":                       "PUT /v1/mods/{name}",
	"POST /v1/{org}/mods/{name}/call":                  "POST /v1/mods/{name}/call",
	"POST /v1/{org}/extensions":                        "GET /v1/org",
	"POST /v1/{org}/extensions/add":                    "POST /v1/connections",
	"POST /v1/{org}/extensions/edit":                   "PUT /v1/connections/{name}/machines",
	"POST /v1/{org}/extensions/refresh":                "POST /v1/connections/{name}/refresh",
	"POST /v1/{org}/extensions/remove":                 "DELETE /v1/connections/{name}",
	"POST /v1/{org}/agents/create":                     "POST /v1/members",
	"POST /v1/{org}/agents/edit":                       "PATCH /v1/members/{id}",
	"POST /v1/{org}/agents/rename":                     "PATCH /v1/members/{id}",
	"POST /v1/{org}/agents/remove":                     "DELETE /v1/members/{id}",
	"POST /v1/{org}/agents/list":                       "GET /v1/hires",
	"POST /v1/{org}/agents/credentials/list":           "GET /v1/credentials",
	"POST /v1/{org}/agents/credentials/set":            "PUT /v1/credentials",
	"POST /v1/{org}/agents/credentials/remove":         "DELETE /v1/credentials/{whose}/{kind}",
	"POST /v1/{org}/agents/credentials/connect":        "POST /v1/credentials/subscriptions/{kind}",
	"POST /v1/{org}/agents/credentials/connect/finish": "POST /v1/credentials/subscriptions/{kind}/finish",
}

// noAPICall are the routes with no call in the API, by why.
var noAPICall = map[string][]string{
	"the compiled machine RPC catalog describes the local binary too; personal keys use members and messages": {"POST /v1/{org}/mods/base"},
	"only a person signed in does it themselves, or what holds a key could give itself more": {
		"GET /api/keys", "POST /api/keys", "DELETE /api/keys/{id}", "POST /api/reached/{token}",
		"GET /api/approval", "POST /api/approval", "GET /api/device", "POST /api/device",
		"PUT /api/agents/{name}/machine-access", "GET /api/agent-machine-access/{id}", "POST /api/agent-machine-access/{id}/confirm",
	},
	"it changes who reaches agents from Slack, or runs an extension's command, which may": {
		"POST /api/agents/{name}/apps/{kind}", "POST /v1/{org}/agents/app", "POST /v1/{org}/ext/{name}/{method}", "POST /v1/{org}/extensions/{name}/command",
		"POST /v1/{org}/extensions/tools/{tool}/call", "POST /v1/{org}/extensions/catalog",
	},
	"it makes, joins, leaves or deletes a whole org, which a key belongs to": {
		"POST /api/orgs", "GET /api/join/{code}", "POST /api/join/{code}", "POST /api/leave", "DELETE /api/org",
	},
	"it ends in the browser that began it":                         {"POST /api/connections/{name}/connect", "POST /api/connections/{name}/items/{item}/connect"},
	"web thread attachments are private to signed-in participants": {"GET /api/messages/files/{id}"},
	"the repository inventory populates the console grant editor":  {"GET /api/repositories"},
	"it is the console's own": {
		"GET /api/me", "POST /api/session", "DELETE /api/session", "POST /api/telemetry",
		"GET /api/photos/people/{id}", "GET /api/photos/machines/{name}", "GET /api/photos/orgs/{org}", "GET /api/photos/agents/{name}",
	},
	"it is a machine's or a hire's own, or for whoever is at the terminal": {
		"GET /v1/{org}/connect", "POST /v1/{org}/leave", "POST /v1/{org}/name", "POST /v1/{org}/messages", "POST /v1/{org}/approvals/poll",
		"POST /v1/{org}/web/login", "POST /v1/{org}/keys", "POST /v1/{org}/start/sessions", "POST /v1/{org}/files",
		"POST /v1/{org}/agents/tool", "POST /v1/{org}/agents/log/open", "POST /v1/{org}/agents/log/commit",
	},
}

// What the console and cdrop can do, the API can, but for noAPICall. A route added to the server fails here until it
// has a call, or a reason to have none.
func TestEveryActionHasAnAPICall(t *testing.T) {
	has := map[string]string{}
	for _, call := range apiCalls(t) {
		has[call] = call
	}
	for route, call := range apiCallFor {
		has[route] = call
	}
	for _, route := range consoleRoutes {
		has[route.api], has[route.console] = route.api, route.api
	}
	for why, routes := range noAPICall {
		for _, route := range routes {
			requiretest.That(t, has[route] == "", "%s has %s, and is said to have no call, as %s", route, has[route], why)
			has[route] = why
		}
	}
	for route, call := range apiCallFor {
		requiretest.That(t, has[call] == call, "%s is said to be done by %s, which is no call of the API", route, call)
	}

	routes := regexp.MustCompile(`"((?:GET|POST|PUT|PATCH|DELETE) (?:/api|/v1/\{org\})/[^"]*)", (?:s|h)\.`)
	served := map[string]bool{}
	files, _ := filepath.Glob("../*/*.go")
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file)
		requiretest.NoError(t, err)
		for _, m := range routes.FindAllStringSubmatch(string(source), -1) {
			if served[m[1]] = true; has[m[1]] == "" {
				t.Errorf("%s has no call in the API: name one in apiCallFor or consoleRoutes, or say why in noAPICall", m[1])
			}
		}
	}
	for route := range has {
		if (strings.HasPrefix(strings.SplitN(route, " ", 2)[1], "/api/") || strings.Contains(route, "{org}/")) && !served[route] {
			t.Errorf("the server has no route %s", route)
		}
	}
}

// A key does at the console's routes what its person may, as an owner only when it manages the org, and nothing that
// is theirs alone.
func TestAKeyDoesWhatItsPersonDoesInTheConsole(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	key := func(b *browser, can string) app { return app{t, l.srv.URL, l.makeKeyTo(b, "key "+can, can).Key} }
	read, message, start, manage := key(l.ada, canRead), key(l.ada, canMessage), key(l.ada, canStart), key(l.ada, canManage)
	bobs := key(l.bob, canStart)
	type body = map[string]any
	for _, tc := range []struct {
		who          app
		method, path string
		in           any
		want         int
	}{
		{read, "GET", "/v1/org", nil, 200},
		{start, "PUT", "/v1/org/name", body{"name": "Lab"}, 403},
		{manage, "PUT", "/v1/org/name", body{"name": "Lab"}, 200},
		{read, "PATCH", "/v1/members/me", body{"name": "countess"}, 403},
		{message, "PATCH", "/v1/members/me", body{"name": "countess"}, 200},
		{message, "PATCH", "/v1/members/bob", body{"name": "robert"}, 400},
		{message, "PATCH", "/v1/members/bob", body{"role": "owner"}, 403},
		{message, "POST", "/v1/members", body{"kind": "group", "name": "devs", "members": []string{"bob", "ops"}}, 201},
		{message, "POST", "/v1/members", body{"kind": "group", "name": "devs", "members": []string{"bob"}}, 409},
		{message, "POST", "/v1/members", body{"kind": "group", "name": "../handle", "members": []string{"bob"}}, 400},
		{message, "PATCH", "/v1/members/devs", body{"members": []string{"bob"}}, 200},
		{read, "GET", "/v1/hires/%2e%2e/machines", nil, 400},
		{bobs, "PATCH", "/v1/members/ops", body{}, 400},
		{read, "DELETE", "/v1/members/devs", nil, 403},
		{message, "DELETE", "/v1/members/devs", nil, 200},
		{message, "POST", "/v1/members", body{"kind": "person"}, 400},
		{message, "POST", "/v1/members", body{"kind": "hire", "name": "triage"}, 403},
		// Without managing the org, an owner's key makes and changes no hire.
		{start, "PATCH", "/v1/members/ops", body{"prompt": "Deploy."}, 403},
		{start, "POST", "/v1/members", body{"kind": "hire", "name": "triage", "key": "sk-ant-right", "e2b_key": "e2b-test-key"}, 403},
		{manage, "POST", "/v1/members", body{"kind": "hire", "name": "triage", "key": "sk-ant-right", "e2b_key": "e2b-test-key"}, 201},
		{manage, "PATCH", "/v1/members/ops", body{"prompt": "Deploy.", "name": "deployer"}, 200},
		{bobs, "PATCH", "/v1/members/deployer", body{"prompt": "Mine."}, 403},
		{bobs, "DELETE", "/v1/members/triage", nil, 403},
		{manage, "DELETE", "/v1/members/triage", nil, 200},
		{read, "GET", "/v1/hires", nil, 200},
		{read, "GET", "/v1/credentials", nil, 200},
		{start, "POST", "/v1/invites", body{"kind": "person"}, 403},
		{manage, "POST", "/v1/invites", body{"kind": "person"}, 201},
		{manage, "GET", "/v1/members/bob/links", nil, 403},
		{read, "GET", "/v1/members/me/links", nil, 200},
		{manage, "GET", "/v1/keys", nil, 404},
		{manage, "DELETE", "/v1/members/bob", nil, 200},
		{bobs, "GET", "/v1/org", nil, 401},
		{manage, "GET", "/v1/members/nobody", nil, 404},
	} {
		// A successful rename can still return "starting" while the hire
		// publishes its new name. Test Bob's permissions against a listed hire.
		if tc.path == "/v1/members/deployer" {
			waitFor(t, "the renamed hire to be listed", func() bool {
				var listed apiMember
				return read.call("GET", tc.path, nil, &listed) == http.StatusOK &&
					listed.Kind == kindHire && listed.Name == "deployer"
			})
		}
		if got := tc.who.call(tc.method, tc.path, tc.in, nil); got != tc.want {
			t.Errorf("%s %s %v: %d, want %d", tc.method, tc.path, tc.in, got, tc.want)
		}
	}

	var deployer apiMember
	requiretest.Equal(t, manage.call("GET", "/v1/members/deployer", nil, &deployer), http.StatusOK)
	requiretest.Slice(t, deployer.Can, []string{"message", "events", "change", "remove"})
	// A call that would change how Ada is notified changes nothing, and says where she does.
	requiretest.Equal(t, l.ada.call("POST", "links?org=lab", true, map[string]string{"channel": "app", "label": "phone"}, nil), http.StatusCreated)
	link := "/v1/members/me/links/" + l.links(l.ada)[0].ID
	for _, call := range [][2]string{{"POST", "/v1/members/me/links"}, {"DELETE", link}, {"POST", link + "/test"}, {"PUT", link + "/prefer"}} {
		var page map[string]string
		requiretest.Equal(t, manage.call(call[0], call[1], map[string]string{"channel": "app"}, &page), http.StatusOK)
		requiretest.That(t, strings.HasSuffix(page["open"], "/?org=lab#links") && len(l.links(l.ada)) == 1, "%v: %v", call, page)
	}
	// An owner no longer, their key manages nothing.
	if _, err := l.server.store.db.Exec(`UPDATE org_members SET role = 'member' WHERE org = 'lab'`); err != nil {
		t.Fatal(err)
	}
	requiretest.Equal(t, manage.call("PUT", "/v1/org/name", map[string]string{"name": "Lab"}, nil), http.StatusForbidden)
}
