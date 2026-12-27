package orgserver

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/pool"
)

func TestAKeyAsksAgentsReadsTheirScreensAndListsPeople(t *testing.T) {
	l := newLab(t)
	box := &paneMachine{fakeMachine: &fakeMachine{name: "box"}}
	box.run(named("lead", "idle", agent("box", "cc-00000001", "/app", pool.RoleMain, "", "")))
	m, err := pool.Join(t.Context(), nil, l.srv.URL, l.invite(l.ada), "box")
	if err != nil {
		t.Fatal(err)
	}
	go local.Daemon{Membership: m, Local: local.Shared{Local: box, All: true, Machine: "box", Accept: pool.AcceptMine}, Accept: pool.AcceptMine, ScanEvery: 20 * time.Millisecond}.Run(t.Context())
	see, message := l.makeKeyTo(l.ada, "see", canRead).Key, l.makeKeyTo(l.ada, "message", canMessage).Key
	path := "/v1/agents/" + l.idOn(see, "box")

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

	var people struct{ People []apiMember }
	if code, _ := l.get(see, "/v1/people", &people); code != http.StatusOK || len(people.People) < 2 {
		t.Fatalf("people: %d %+v", code, people)
	}
	for _, p := range people.People {
		if p.You != (len(p.Machines) == 1 && p.Machines[0] == "box") {
			t.Errorf("person %+v", p)
		}
	}
}

func TestAMachineReadsEventsAndConversationsAndSendsOnce(t *testing.T) {
	l := newLab(t)
	desk := l.work(l.ada, "desk", pool.AcceptOrg)
	desk.say("cc-00000001", "first", "second", "third")
	laptop := &fakeMachine{name: "laptop"}
	laptop.run(named("me", "idle", agent("laptop", "cc-00000009", "/app", pool.RoleMain, "", "")))
	c := l.add(l.invite(l.ada), laptop, pool.AcceptOrg)
	ctx := context.Background()
	const there = "desk/cc-00000001"
	waitFor(t, "both machines", func() bool { list, _ := c.List(ctx, pool.Selector{}); return len(list) == 2 })

	var events pool.EventsResult
	if err := c.Post(ctx, "events", pool.LocalEvents{ID: there, Limit: 2}, &events); err != nil || len(events.Events) != 2 || events.Events[1].Text != "third" || !events.More {
		t.Fatalf("events: %+v, %v", events, err)
	}

	send := pool.SendRequest{Target: pool.Selector{ID: there}, Text: "go", Agent: "cc-00000009", IdempotencyKey: "k"}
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
	for _, req := range []pool.SendRequest{
		{Target: pool.Selector{All: true}, Text: "go", IdempotencyKey: "k"},
		{To: "#eng", Text: "go", IdempotencyKey: "k"},
	} {
		if _, err := c.Send(ctx, req); code(err) != "bad_request" {
			t.Errorf("a key on %+v: %v", req, err)
		}
	}

	var talk pool.ConversationsResult
	if err := c.Post(ctx, "conversations", pool.ConversationsRequest{}, &talk); err != nil || len(talk.Conversations) != 1 ||
		talk.Conversations[0].Agents != [2]string{there, "laptop/cc-00000009"} {
		t.Fatalf("conversations: %+v, %v", talk, err)
	}
	if err := c.Post(ctx, "conversations", pool.ConversationsRequest{Since: time.Now().Add(time.Hour).UnixMilli()}, &talk); err != nil || len(talk.Conversations) != 0 {
		t.Fatalf("conversations from later: %+v, %v", talk, err)
	}
}
