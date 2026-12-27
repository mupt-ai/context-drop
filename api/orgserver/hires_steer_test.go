package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// steeringWorker is a stand-in worker that hangs on "stall once" until resumed, and lets messages join a turn.
func steeringWorker(t *testing.T) *fakeWorker {
	w := newFakeWorker(t)
	w.stall, w.stalled, w.resume = true, make(chan struct{}), make(chan struct{})
	w.steers.Store(true)
	w.tookSteer = make(chan string, 16)
	return w
}

// stalledOn sends "stall once" with send and waits for the worker to hang on it.
func stalledOn(t *testing.T, w *fakeWorker, send func()) {
	t.Helper()
	send()
	select {
	case <-w.stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the model was never asked")
	}
}

// tookSteer waits for the worker to be handed text to join the turn it is on.
func tookSteer(t *testing.T, w *fakeWorker, text string) {
	t.Helper()
	select {
	case got := <-w.tookSteer:
		if got != text {
			t.Fatalf("the turn was handed %q, want %q", got, text)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the turn was never handed %q", text)
	}
}

// tookNoSteer checks that the worker is handed nothing to join its turn for a while.
func tookNoSteer(t *testing.T, w *fakeWorker) {
	t.Helper()
	select {
	case got := <-w.tookSteer:
		t.Fatalf("the turn was handed %q", got)
	case <-time.After(300 * time.Millisecond):
	}
}

// seenNow asks the hire's machine, as a receipt does, whether it has taken in text, sent at sent.
func seenNow(t *testing.T, o *org, agent, text string, sent int64) bool {
	t.Helper()
	machine, session, _ := pool.SplitID(agent)
	raw, perr := o.server.callFor(context.Background(), 10*time.Second, "acme", machine, "seen",
		pool.LocalSeen{ID: session, Messages: []pool.SeenMessage{{Text: text, At: sent}}})
	if perr != nil {
		t.Fatal(perr)
	}
	var seen pool.SeenResult
	if err := json.Unmarshal(raw, &seen); err != nil {
		t.Fatal(err)
	}
	return len(seen.At) == 1 && seen.At[0] > 0
}

// lastTurnText is the text of the last message the worker was given a turn for.
func lastTurnText(w *fakeWorker) string {
	given := w.given()
	if len(given) == 0 {
		return ""
	}
	return given[len(given)-1].Text
}

// A message that comes while the hire is in the middle of a long turn joins that turn: the agent takes it
// in at once, which its receipt says, rather than leaving it behind the turn as "busy with a long task", and answers
// it in the same turn, once.
func TestAMessageThatComesMidTurnJoinsIt(t *testing.T) {
	w := steeringWorker(t)
	ext := newAgents(t, "")
	ext.Worker = w.URL
	o := newOrg(t, ext)
	c := o.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	ctx := context.Background()
	stalledOn(t, w, func() {
		if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "stall once"}); err != nil {
			t.Fatal(err)
		}
	})
	sent := time.Now().UnixMilli()
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "also check the build"}); err != nil {
		t.Fatal(err)
	}
	tookSteer(t, w, "also check the build")
	if !seenNow(t, o, agent, "also check the build", sent) {
		t.Fatal("a message handed to the running turn is not taken in, so its sender would hear the agent is busy")
	}
	close(w.resume)
	waitFor(t, "both messages to be answered once, in one turn", func() bool {
		return handledOnce(c, agent, "stall once") && handledOnce(c, agent, "also check the build") && waiting(c) == 0
	})
	if n := len(w.given()); n != 1 {
		t.Fatalf("the worker was given %d turns, want 1: the message that joined the turn was given one of its own too", n)
	}
}

// A message handed to a turn that ends before it can join (the worker's steer comes too late) is not lost: it goes
// back to waiting, and has a turn of its own, once.
func TestAMessageATurnEndsBeforeIsAnsweredInATurnOfItsOwn(t *testing.T) {
	w := steeringWorker(t)
	w.refuseSteers.Store(true)
	ext := newAgents(t, "")
	ext.Worker = w.URL
	o := newOrg(t, ext)
	c := o.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	ctx := context.Background()
	stalledOn(t, w, func() {
		if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "stall once"}); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "one more thing"}); err != nil {
		t.Fatal(err)
	}
	tookSteer(t, w, "one more thing")
	close(w.resume)
	waitFor(t, "the message to be answered in a turn of its own", func() bool {
		return handledOnce(c, agent, "stall once") && handledOnce(c, agent, "one more thing") && waiting(c) == 0
	})
	if n := len(w.given()); n != 2 || !strings.HasSuffix(lastTurnText(w), "\n\none more thing") {
		t.Fatalf("the worker was given %d turns, the last %q; want the message given a turn of its own", n, lastTurnText(w))
	}
}

// A message from someone else than the one the running turn works for never joins it: the turn's tools act for its
// requester, so the message waits, untaken, for a turn that works for its own sender.
func TestAMessageFromAnotherRequesterWaitsForItsOwnTurn(t *testing.T) {
	w := steeringWorker(t)
	ext := newAgents(t, "")
	ext.Worker = w.URL
	o := staffedOrg(t, ext)
	o.people(t)
	agent := o.ops(t)
	stalledOn(t, w, func() { o.personDM(t, "u_ada", "stall once") })
	sent := time.Now().UnixMilli()
	o.personDM(t, "u_bob", "bob's question")
	tookNoSteer(t, w)
	if seenNow(t, o.org, agent, "bob's question", sent) {
		t.Fatal("another requester's message is taken in by a turn it may not join")
	}
	// Ada's own next message joins; Bob's, which came before it, keeps it waiting behind him, in order.
	o.personDM(t, "u_ada", "ada again")
	tookNoSteer(t, w)
	close(w.resume)
	waitFor(t, "each message to be answered once", func() bool {
		return fixtureHandledOnce(t, o.org, "acme", agent, "stall once") && fixtureHandledOnce(t, o.org, "acme", agent, "bob's question") && fixtureHandledOnce(t, o.org, "acme", agent, "ada again") && waiting(o.c) == 0
	})
	if n := len(w.given()); n < 2 || !strings.HasSuffix(w.given()[1].Text, "\n\nbob's question") {
		t.Fatalf("bob's message did not have a turn of its own: %d turns", n)
	}
}

// An app's message never joins a person's turn, nor a person's an app's: an app's turn has its key's tools and answers
// its own conversation, and a person's has the agent's tools and no message_app.
func TestAPersonsMessageNeverJoinsAnAppsTurn(t *testing.T) {
	w := steeringWorker(t)
	ext := newAgents(t, "")
	ext.Worker, ext.TurnTimeout = w.URL, time.Hour
	o := staffedOrg(t, ext)
	o.people(t)
	agent := o.ops(t)
	term := o.app(t, "acme", "ops", makeKey(t, o.c, "ops", "terminal").Key)
	var s sent
	stalledOn(t, w, func() { _, s = term.send("tty", "r1", "stall once") })
	o.personDM(t, "u_ada", "a person's question")
	tookNoSteer(t, w)
	close(w.resume)
	term.done("tty", s.Message)
	waitFor(t, "the person's message to be answered in a turn of its own", func() bool {
		return fixtureHandledOnce(t, o.org, "acme", agent, "a person's question") && waiting(o.c) == 0
	})
	if n := len(w.given()); n != 2 {
		t.Fatalf("the worker was given %d turns, want 2", n)
	}
}

func TestAnAppsMessageNeverJoinsAPersonsTurn(t *testing.T) {
	w := steeringWorker(t)
	ext := newAgents(t, "")
	ext.Worker, ext.TurnTimeout = w.URL, time.Hour
	o := staffedOrg(t, ext)
	o.people(t)
	o.ops(t)
	term := o.app(t, "acme", "ops", makeKey(t, o.c, "ops", "terminal").Key)
	stalledOn(t, w, func() { o.personDM(t, "u_ada", "stall once") })
	_, s := term.send("tty", "r1", "an app's question")
	tookNoSteer(t, w)
	close(w.resume)
	if got := replies(term.done("tty", s.Message), s.Message); len(got) != 1 || got[0] != "you said: an app's question" {
		t.Fatalf("the app's answer: %q", got)
	}
	if n := len(w.given()); n != 2 {
		t.Fatalf("the worker was given %d turns, want 2", n)
	}
}

// A server that stops in the middle of a turn that messages had joined leaves them on the record with it: the next
// server carries on with the turn, its worker is handed them again, and each is answered once.
func TestMessagesThatJoinedATurnAServerStoppedInAreAnsweredOnceByTheNext(t *testing.T) {
	store := testStore(t)
	stalling := steeringWorker(t)
	stalling.resume = nil // it hangs until the server stops
	one := newAgents(t, "")
	one.Worker = stalling.URL
	first := newOrgOn(t, store, one)
	c := first.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	stalledOn(t, stalling, func() {
		if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "stall once"}); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "joined before the stop"}); err != nil {
		t.Fatal(err)
	}
	tookSteer(t, stalling, "joined before the stop")
	first.stop()

	next := newAgents(t, "")
	nw := fakeWorkerOf(t, next)
	nw.steers.Store(true)
	second := newOrgOn(t, store, next)
	c.Server = second.srv.URL
	waitFor(t, "the next server to answer both messages once", func() bool {
		return handledOnce(c, agent, "stall once") && handledOnce(c, agent, "joined before the stop") && waiting(c) == 0
	})
	for _, g := range nw.given() {
		if strings.HasSuffix(g.Text, "joined before the stop") {
			t.Fatal("a message that joined a turn was given a turn of its own as well")
		}
	}
	// And the next message is the next server's to steer or run as usual.
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after the move"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the next message to be answered", func() bool { return handledOnce(c, agent, "after the move") && waiting(c) == 0 })
}

func TestSteeringRechecksMembership(t *testing.T) {
	t.Run("first handoff", func(t *testing.T) { steerAfterRejoin(t, false) })
	t.Run("replay", func(t *testing.T) { steerAfterRejoin(t, true) })
}

func steerAfterRejoin(t *testing.T, replay bool) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	w.stall, w.stalled, w.resume = true, make(chan struct{}), make(chan struct{})
	defer close(w.resume)
	l := newLab(t, ext)
	if got := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "team", People: hires.PeopleOrg, Key: "sk-ant-right"}, nil); got != 201 {
		t.Fatal(got)
	}
	send := func(text string) {
		if got := l.bob.call("POST", "agents/team/messages?org=lab", true, map[string]string{"text": text}, nil); got != 202 {
			t.Fatal(got)
		}
	}
	stalledOn(t, w, func() { send("stall once") })
	send("check the build")
	turn := w.given()[0]
	log := logAt{api: l.srv.URL, org: "lab", token: turn.Token}
	catchUp := func() (int, int) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		res, err := steerStream(ctx, log, turn.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var messages []steerMessage
		if res.StatusCode == 200 {
			if err := json.NewDecoder(res.Body).Decode(&messages); err != nil {
				t.Fatal(err)
			}
		}
		return res.StatusCode, len(messages)
	}
	if replay {
		if code, n := catchUp(); code != 200 || n != 1 {
			t.Fatalf("first offer: %d, %d messages", code, n)
		}
	}
	if _, err := l.server.store.db.Exec(`UPDATE org_members SET added_at=? WHERE org='lab' AND user_id IN (SELECT id FROM users WHERE name='Bob')`, now()); err != nil {
		t.Fatal(err)
	}
	if code, n := catchUp(); code != 404 || n != 0 {
		t.Fatalf("replayed after rejoin: %d, %d messages", code, n)
	}
}

func TestSteeringAcrossPostgresServersAndReconnect(t *testing.T) {
	if os.Getenv("CONTEXT_DROP_TEST_POSTGRES") == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to test cross-instance steering")
	}
	addr := testDatabase(t)
	w := steeringWorker(t)
	w.steers.Store(false) // this test opens the worker's subscription itself
	server := func() *org {
		st, err := OpenStore(addr)
		if err != nil {
			t.Fatal(err)
		}
		st.SetSealKey("token-key")
		t.Cleanup(func() { st.Close() })
		ext := newAgents(t, "")
		ext.Worker = w.URL
		return newOrgOn(t, st, ext)
	}
	a := server()
	c := a.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var once sync.Once
	resume := func() { once.Do(func() { close(w.resume) }) }
	t.Cleanup(resume)
	send := func(c pool.Client, text string) {
		t.Helper()
		if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	stalledOn(t, w, func() { send(c, "stall once") })
	primary := w.given()[0]
	b := server() // cannot be hosting the turn started before it existed
	open := func(s *org, have []string) (*json.Decoder, func()) {
		t.Helper()
		streamCtx, stop := context.WithCancel(ctx)
		res, err := steerStream(streamCtx, logAt{api: s.srv.URL, org: "acme", token: primary.Token}, primary.ID, have)
		if err != nil {
			stop()
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusOK {
			stop()
			res.Body.Close()
			t.Fatalf("steering stream HTTP %d", res.StatusCode)
		}
		return json.NewDecoder(res.Body), func() { stop(); res.Body.Close() }
	}
	frame := func(d *json.Decoder) []steerMessage {
		t.Helper()
		var got []steerMessage
		if err := d.Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	d, stop := open(b, nil)
	defer stop()
	if got := frame(d); len(got) != 0 {
		t.Fatal("expected empty initial snapshot")
	}
	send(c, "committed on the other server")
	first := frame(d)
	if len(first) != 1 || !strings.HasSuffix(first[0].Text, "committed on the other server") {
		t.Fatalf("wrong cross-instance frame: %+v", first)
	}
	stop()
	send(c, "committed while disconnected")
	d, stop = open(a, []string{first[0].ID})
	defer stop()
	if got := frame(d); len(got) != 1 || !strings.HasSuffix(got[0].Text, "committed while disconnected") {
		t.Fatalf("reconnect did not recover exactly the missing job: %+v", got)
	}
	resume()
}
