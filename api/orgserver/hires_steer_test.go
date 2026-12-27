package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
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

// wsTestWorker accepts /v1/agent WebSocket connections for direct frame assertions
// and delegates non-WebSocket worker endpoints (such as /v1/check) to fallback.
func wsTestWorker(t *testing.T, fallback http.Handler) (string, <-chan *websocket.Conn, func(*websocket.Conn)) {
	t.Helper()
	conns := make(chan *websocket.Conn, 8)
	var mu sync.Mutex
	release := map[*websocket.Conn]chan struct{}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agent" {
			fallback.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("X-Agents-Token") != workerSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		done := make(chan struct{})
		mu.Lock()
		release[c] = done
		mu.Unlock()
		conns <- c
		select {
		case <-done:
		case <-r.Context().Done():
		}
		_ = c.CloseNow()
	}))
	closeConn := func(c *websocket.Conn) {
		mu.Lock()
		done := release[c]
		delete(release, c)
		mu.Unlock()
		_ = c.CloseNow()
		if done != nil {
			close(done)
		}
	}
	t.Cleanup(func() {
		mu.Lock()
		for c, done := range release {
			delete(release, c)
			_ = c.CloseNow()
			close(done)
		}
		mu.Unlock()
		srv.Close()
	})
	return srv.URL, conns, closeConn
}

func readWSFrame(t *testing.T, ctx context.Context, c *websocket.Conn) map[string]any {
	t.Helper()
	var f map[string]any
	if err := wsjson.Read(ctx, c, &f); err != nil {
		t.Fatalf("read ws frame: %v", err)
	}
	return f
}

func assertNoSteerStreamRoute(t *testing.T, apiURL, org, token string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, apiURL+"/v1/"+org+"/agents/steer/stream", bytes.NewReader([]byte(`{"turn":"t1"}`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("old /agents/steer/stream returned HTTP %d, want 404", res.StatusCode)
	}
}

func TestSteeringRechecksMembership(t *testing.T) {
	t.Run("first handoff", func(t *testing.T) { steerAfterRejoin(t, false) })
	t.Run("replay", func(t *testing.T) { steerAfterRejoin(t, true) })
}

func steerAfterRejoin(t *testing.T, replay bool) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	wsURL, conns, closeConn := wsTestWorker(t, http.HandlerFunc(w.serve))
	ext.Worker = wsURL
	l := newLab(t, ext)
	if got := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "team", People: hires.PeopleOrg, Key: "sk-ant-right"}, nil); got != 201 {
		t.Fatal(got)
	}
	send := func(text string) {
		if got := l.bob.call("POST", "agents/team/messages?org=lab", true, map[string]string{"text": text}, nil); got != 202 {
			t.Fatal(got)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	send("stall once")
	c1 := <-conns
	defer closeConn(c1)
	avail := readWSFrame(t, ctx, c1)
	if avail["type"] != "available" {
		t.Fatalf("expected available frame, got %v", avail)
	}
	primaryID := avail["id"].(string)
	if err := wsjson.Write(ctx, c1, map[string]string{"type": "claim", "id": primaryID}); err != nil {
		t.Fatal(err)
	}
	run := readWSFrame(t, ctx, c1)
	if run["type"] != "run" {
		t.Fatalf("expected run frame, got %v", run)
	}
	in := run["input"].(map[string]any)
	assertNoSteerStreamRoute(t, l.srv.URL, "lab", in["token"].(string))

	var bobID, oldEpoch string
	if err := l.server.store.db.QueryRow(`SELECT m.user_id, m.added_at FROM org_members m JOIN users u ON u.id = m.user_id WHERE m.org='lab' AND u.name='Bob'`).Scan(&bobID, &oldEpoch); err != nil {
		t.Fatal(err)
	}
	rejoinBob := func() {
		if _, err := l.server.store.db.Exec(`UPDATE org_members SET added_at=? WHERE org='lab' AND user_id=?`, "2099-01-01T00:00:00Z", bobID); err != nil {
			t.Fatal(err)
		}
	}

	if replay {
		send("check the build")
		offer := readWSFrame(t, ctx, c1)
		if offer["type"] != "offer" || offer["turn"] != primaryID {
			t.Fatalf("expected initial WS offer, got %v", offer)
		}
		rejoinBob()
		closeConn(c1)
		// Reconnect must not replay the offer or dispatch the revoked member's turn.
		c2 := <-conns
		defer closeConn(c2)
		if f := readWSFrame(t, ctx, c2); f["type"] != "available" || f["id"] != primaryID {
			t.Fatalf("reconnect available: %v", f)
		}
		if err := wsjson.Write(ctx, c2, map[string]string{"type": "claim", "id": primaryID}); err != nil {
			t.Fatal(err)
		}
		var unexpected map[string]any
		if err := wsjson.Read(ctx, c2, &unexpected); err == nil {
			t.Fatalf("replayed revoked member after rejoin: %v", unexpected)
		}
		return
	}

	// First handoff: Bob's membership epoch changes before a queued follow-up
	// from the old epoch can be offered over WebSocket.
	rejoinBob()
	changeAgentsState(t, l, func(st map[string]any) {
		a := st["agents"].(map[string]any)["team"].(map[string]any)
		pending := a["pending"].([]any)
		a["pending"] = append(pending, map[string]any{
			"id": "late-offer", "text": "check the build", "at": now(),
			"requester": bobID, "member_since": oldEpoch,
		})
	})
	l.server.store.signals.wake("hires/lab/team")
	var unexpected map[string]any
	if err := wsjson.Read(ctx, c1, &unexpected); err == nil {
		t.Fatalf("offered revoked member's follow-up over WS: %v", unexpected)
	}
}

func TestSteeringAcrossPostgresServersAndReconnect(t *testing.T) {
	if os.Getenv("CONTEXT_DROP_TEST_POSTGRES") == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to test cross-instance steering")
	}
	addr := testDatabase(t)
	w := newFakeWorker(t)
	wsURL, conns, closeConn := wsTestWorker(t, http.HandlerFunc(w.serve))
	server := func() *org {
		st, err := OpenStore(addr)
		if err != nil {
			t.Fatal(err)
		}
		st.SetSealKey("token-key")
		t.Cleanup(func() { st.Close() })
		ext := newAgents(t, "")
		ext.Worker = wsURL
		return newOrgOn(t, st, ext)
	}
	a := server()
	c := a.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "stall once"}); err != nil {
		t.Fatal(err)
	}
	c1 := <-conns
	defer closeConn(c1)
	avail := readWSFrame(t, ctx, c1)
	if avail["type"] != "available" {
		t.Fatalf("expected available, got %v", avail)
	}
	primaryID := avail["id"].(string)
	if err := wsjson.Write(ctx, c1, map[string]string{"type": "claim", "id": primaryID}); err != nil {
		t.Fatal(err)
	}
	run := readWSFrame(t, ctx, c1)
	if run["type"] != "run" {
		t.Fatalf("expected run, got %v", run)
	}
	b := server() // cannot be hosting the turn started before it existed
	assertNoSteerStreamRoute(t, b.srv.URL, "acme", run["input"].(map[string]any)["token"].(string))

	// Commit a compatible follow-up on server b; Postgres NOTIFY wakes server a
	// and pushes the offer over its active worker WebSocket.
	enqueueOnB := func(id, text string) {
		var st map[string]any
		err := (host{s: b.server}).UpdateAndSignal(ctx, hires.Name, "acme", &st, "hires/acme/ops", func() error {
			ops := st["agents"].(map[string]any)["ops"].(map[string]any)
			pending := ops["pending"].([]any)
			first := pending[0].(map[string]any)
			ops["pending"] = append(pending, map[string]any{
				"id": id, "text": text, "at": now(), "sender": first["sender"],
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	enqueueOnB("cross-1", "committed on the other server")
	offer1 := readWSFrame(t, ctx, c1)
	if offer1["type"] != "offer" || offer1["input"].(map[string]any)["id"] != "cross-1" {
		t.Fatalf("wrong cross-instance WS offer: %v", offer1)
	}

	// Disconnect the WebSocket, commit another follow-up while disconnected,
	// and verify durable reconnect carries steer_replay and resends both offers.
	closeConn(c1)
	enqueueOnB("cross-2", "committed while disconnected")
	c2 := <-conns
	defer closeConn(c2)
	if f := readWSFrame(t, ctx, c2); f["type"] != "available" || f["id"] != primaryID {
		t.Fatalf("reconnect available: %v", f)
	}
	if err := wsjson.Write(ctx, c2, map[string]string{"type": "claim", "id": primaryID}); err != nil {
		t.Fatal(err)
	}
	run2 := readWSFrame(t, ctx, c2)
	if run2["type"] != "run" {
		t.Fatalf("reconnect run: %v", run2)
	}
	in2 := run2["input"].(map[string]any)
	replayRaw, _ := in2["steer_replay"].([]any)
	if len(replayRaw) != 1 || replayRaw[0] != "cross-1" {
		t.Fatalf("reconnect steer_replay = %v, want [cross-1]", in2["steer_replay"])
	}
	var gotOffers []string
	for range 2 {
		f := readWSFrame(t, ctx, c2)
		if f["type"] != "offer" {
			t.Fatalf("expected resent offer, got %v", f)
		}
		gotOffers = append(gotOffers, f["input"].(map[string]any)["id"].(string))
	}
	if !slices.Equal(gotOffers, []string{"cross-1", "cross-2"}) {
		t.Fatalf("reconnect offers = %v, want [cross-1 cross-2]", gotOffers)
	}
	if err := wsjson.Write(ctx, c2, map[string]any{"type": "receipt", "id": primaryID, "status": 200, "result": map[string]any{"steered": gotOffers}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reconnected receipt to settle all inputs", func() bool { return waiting(c) == 0 })
}
