package orgserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/hires"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/workertest"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// steeringAgents is a hire extension whose stand-in worker hangs on "stall once" until resumed, and lets messages
// join a turn. services/server/hires tests which messages may join one; these test what comes of it across the server.
func steeringAgents(t *testing.T) (*hires.Ext, *fakeWorker) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	w.Stall, w.Stalled, w.Resume = true, make(chan struct{}), make(chan struct{})
	w.Steers.Store(true)
	w.TookSteer = make(chan string, 16)
	return ext, w
}

// stalledOn sends "stall once" with send and waits for the worker to hang on it.
func stalledOn(t *testing.T, w *fakeWorker, send func()) {
	t.Helper()
	send()
	select {
	case <-w.Stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the model was never asked")
	}
}

// tookSteer waits for the worker to be handed text to join the turn it is on.
func tookSteer(t *testing.T, w *fakeWorker, text string) {
	t.Helper()
	select {
	case got := <-w.TookSteer:
		requiretest.Equal(t, got, text)
	case <-time.After(10 * time.Second):
		t.Fatalf("the turn was never handed %q", text)
	}
}

// tookNoSteer checks that the worker is handed nothing to join its turn for a while.
func tookNoSteer(t *testing.T, w *fakeWorker) {
	t.Helper()
	select {
	case got := <-w.TookSteer:
		t.Fatalf("the turn was handed %q", got)
	case <-time.After(300 * time.Millisecond):
	}
}

// seenNow asks the hire's machine, as a receipt does, whether it has taken in text, sent at sent.
func seenNow(t *testing.T, o *org, agent, text string, sent int64) bool {
	t.Helper()
	machine, session, _ := agentapi.SplitID(agent)
	raw, perr := o.server.callFor(context.Background(), 10*time.Second, "acme", machine, "seen",
		agentapi.LocalSeen{ID: session, Messages: []agentapi.SeenMessage{{Text: text, At: sent}}})
	if perr != nil {
		t.Fatal(perr)
	}
	var seen agentapi.SeenResult
	requiretest.NoError(t, json.Unmarshal(raw, &seen))
	return len(seen.At) == 1 && seen.At[0] > 0
}

// A message that comes while the hire is in the middle of a long turn joins that turn: the agent takes it
// in at once, which its receipt says, rather than leaving it behind the turn as "busy with a long task", and answers
// it in the same turn, once. When the turn ends before it can join, it has a turn of its own instead.
func TestAMessageThatComesMidTurnIsAnsweredOnce(t *testing.T) {
	for _, late := range []bool{false, true} {
		turns := 1
		if late {
			turns = 2
		}
		ext, w := steeringAgents(t)
		w.RefuseSteers.Store(late)
		o := newOrg(t, ext)
		c := o.join(&fakeMachine{name: "laptop"})
		agent := staff(t, c)
		stalledOn(t, w, func() { tell(t, c, agent, "stall once") })
		sent := time.Now().UnixMilli()
		tell(t, c, agent, "also check the build")
		tookSteer(t, w, "also check the build")
		requiretest.That(t, seenNow(t, o, agent, "also check the build", sent), "a message handed to the running turn is not taken in, so its sender would hear the agent is busy")
		close(w.Resume)
		waitFor(t, "both messages to be answered once", func() bool {
			return handledOnce(c, agent, "stall once") && handledOnce(c, agent, "also check the build") && waiting(c) == 0
		})
		requiretest.Equal(t, len(w.Given()), turns)
	}
}

func TestDMBurstJoinsRunningTurnInOrder(t *testing.T) {
	ext, w := steeringAgents(t)
	o := staffedOrg(t, ext)
	o.people(t)
	agent := o.ops(t)
	stalledOn(t, w, func() { o.personDM(t, "u_ada", "stall once") })
	var messages []string
	for i := 1; i <= 20; i++ {
		text := fmt.Sprintf("follow-up %d", i)
		messages = append(messages, text)
		o.personDM(t, "u_ada", text)
	}
	for _, text := range messages {
		tookSteer(t, w, text)
	}
	close(w.Resume)
	waitFor(t, "the burst to settle", func() bool { return waiting(o.c) == 0 })
	requiretest.Equal(t, len(w.Given()), 1)
	for _, text := range messages {
		requiretest.That(t, fixtureHandledOnce(t, o.org, "acme", agent, text), "expected exactly one answer to %q", text)
	}
}

// Anyone's message joins the running turn, which then works for nobody in particular: an agent Bob asks for on Ada's
// machine needs Ada's word, though the turn began with a message of hers.
func TestAMessageFromAnotherPersonJoinsTheTurnWithoutItsRights(t *testing.T) {
	ext, w := steeringAgents(t)
	o := staffedOrg(t, ext)
	o.people(t)
	agent := o.ops(t)
	mini := &startingMachine{fakeMachine: &fakeMachine{name: "mini"}}
	o.joinAs("mini", local.Shared{Local: mini, All: true, Machine: "mini", AllowStart: []string{agent}, StartIn: func(string) []string { return []string{"/work"} }})
	requiretest.NoError(t, o.server.store.exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', 'mini', 'u_ada')`))
	waitFor(t, "mini to connect", func() bool {
		list, err := o.server.store.Machines("acme")
		return err == nil && slices.ContainsFunc(list, func(m agentapi.MachineInfo) bool { return m.Name == "mini" && m.Online })
	})

	stalledOn(t, w, func() { o.personDM(t, "u_ada", "stall once") })
	turn := w.Given()[0]
	start := func() string {
		t.Helper()
		var out struct{ Text string }
		log := &workertest.Log{API: o.srv.URL, Org: "acme", Token: turn.Token}
		_, err := log.Call("tool", map[string]any{"tool": "start_agent", "turn": turn.ID, "scope": turn.Scope,
			"args": map[string]any{"harness": "claude", "machine": "mini", "prompt": "look around", "name": "A Job"}}, &out)
		return out.Text + fmt.Sprint(err)
	}
	requiretest.Contains(t, start(), "Started mini/")

	o.personDM(t, "u_bob", "start one on mini for me")
	tookSteer(t, w, "start one on mini for me")
	o.personDM(t, "u_ada", "ada again")
	tookSteer(t, w, "ada again")
	requiretest.Contains(t, start(), "Ada approves this start first")
	requiretest.Equal(t, mini.starts(), 1)

	close(w.Resume)
	waitFor(t, "each message to be answered once", func() bool {
		return !slices.ContainsFunc([]string{"stall once", "start one on mini for me", "ada again"}, func(text string) bool {
			return !fixtureHandledOnce(t, o.org, "acme", agent, text)
		}) && waiting(o.c) == 0
	})
	requiretest.Equal(t, len(w.Given()), 1)
}

// A server that stops in the middle of a turn leaves it on the record, with the messages that joined it: the next
// server, which has nothing of the first's, carries on with the turn, and each message is answered once.
func TestMessagesThatJoinedATurnAServerStoppedInAreAnsweredOnceByTheNext(t *testing.T) {
	store := testStore(t)
	one, stalling := steeringAgents(t)
	first := newOrgOn(t, store, one)
	c := first.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	stalledOn(t, stalling, func() { tell(t, c, agent, "stall once") })
	tell(t, c, agent, "joined before the stop")
	tookSteer(t, stalling, "joined before the stop")
	first.stop()

	next := newAgents(t, "")
	nw := fakeWorkerOf(t, next)
	nw.Steers.Store(true)
	second := newOrgOn(t, store, next)
	c.Server = second.srv.URL
	waitFor(t, "the next server to answer both messages once", func() bool {
		return handledOnce(c, agent, "stall once") && handledOnce(c, agent, "joined before the stop") && waiting(c) == 0
	})
	if slices.ContainsFunc(nw.Given(), func(g workerTurn) bool { return strings.HasSuffix(g.Text, "joined before the stop") }) {
		t.Fatal("a message that joined a turn was given a turn of its own as well")
	}
	// And the next message is the next server's to steer or run as usual.
	tell(t, c, agent, "after the move")
	waitFor(t, "the next message to be answered", func() bool { return handledOnce(c, agent, "after the move") && waiting(c) == 0 })
}

// A follow-up queued by someone who has left the org and joined again since is not handed to the turn, which stops:
// it too works for who they were before.
func TestSteeringRechecksMembership(t *testing.T) {
	ext, w := steeringAgents(t)
	l := newLab(t, ext)
	makeHire(t, l.ada, hireapi.Settings{Name: "team", Key: "sk-ant-right"})
	stalledOn(t, w, func() { consoleSend(t, l.bob, "team", "stall once") })
	rejoined(t, l, "Bob", "2099-01-01T00:00:00Z")
	changeAgentsState(t, l, func(st map[string]any) {
		a := st["agents"].(map[string]any)["team"].(map[string]any)
		pending := a["pending"].([]any)
		late := map[string]any{}
		for k, v := range pending[0].(map[string]any) {
			if k == "direct" || k == "requester" || k == "member_since" || k == "at" {
				late[k] = v
			}
		}
		late["id"], late["text"] = "late-offer", "check the build"
		a["pending"] = append(pending, late)
	})
	l.server.store.signals.wake("hires/lab/team")
	waitFor(t, "the revoked turn to stop", func() bool {
		a := consoleAgents(t, l.ada)["team"]
		return a.Waiting == 0 && a.Failed != ""
	})
	tookNoSteer(t, w)
	requiretest.Equal(t, len(w.Given()), 1)
}

// asTurn calls a tool, or commits to the log, as the worker does in the middle of turn.
func asTurn(t *testing.T, l lab, turn workerTurn, tool string, args any) (code int, text string) {
	t.Helper()
	log := &workertest.Log{API: l.srv.URL, Org: "lab", Token: turn.Token}
	var out struct{ Text string }
	code, err := log.Call("tool", map[string]any{"tool": tool, "args": args, "turn": turn.ID, "scope": turn.Scope}, &out)
	if err != nil {
		return code, err.Error()
	}
	return code, out.Text
}

// A hire given another model in the middle of a turn ends the turn on the one it began with, tools and all. What comes
// after the change waits for the next turn, which is on the new model. Its key was not taken away, nor was anything else.
func TestATurnEndsOnTheModelItBeganWith(t *testing.T) {
	ext, w := steeringAgents(t)
	l := newLab(t, ext)
	sonnet := hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}
	opus := hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}
	labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", Model: hireapi.Model{Provider: "anthropic"}}, nil, 200)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", KeySaved: true, Model: sonnet}).Agent
	stalledOn(t, w, func() { consoleSend(t, l.ada, "ops", "stall once") })
	consoleSend(t, l.bob, "ops", "before the change")
	tookSteer(t, w, "before the change")

	labCall(t, l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", Key: "sk-ant-right-too", Model: opus}, nil, 200)
	consoleSend(t, l.ada, "ops", "after the change")
	tookNoSteer(t, w)
	code, text := asTurn(t, l, w.Given()[0], "members", map[string]any{})
	requiretest.That(t, code == http.StatusOK, "the turn lost its tools: %d %s", code, text)

	close(w.Resume)
	waitFor(t, "every message to be answered", func() bool { return consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	for _, text := range []string{"stall once", "before the change", "after the change"} {
		requiretest.That(t, fixtureHandledOnce(t, l.org, "lab", ops, text), "expected one answer to %q", text)
	}
	turns := w.Given()
	requiretest.Equal(t, len(turns), 2)
	requiretest.That(t, turns[0].Model.Model == sonnet.Model && turns[0].Key == "sk-ant-right", "first turn: %+v", turns[0])
	requiretest.That(t, turns[1].Model.Model == opus.Model && turns[1].Key == "sk-ant-right-too", "second turn: %+v", turns[1])
	requiretest.Equal(t, consoleAgents(t, l.ada)["ops"].Failed, "")
}

// Taking something away stops the turn at once, also after the hire was given another model: a tool, or the saved key
// the turn began with, which the hire itself is no longer on.
func TestTakingAwayStopsTheTurnAfterAChangeOfModel(t *testing.T) {
	for what, take := range map[string]func(l lab){
		"tool": func(l lab) {
			labCall(t, l.ada, "PUT", "agents/ops", map[string][]string{"deny": {"bash"}}, nil, 200)
		},
		"saved key": func(l lab) {
			labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right-again", Model: hireapi.Model{Provider: "anthropic"}}, nil, 200)
		},
	} {
		t.Run(what, func(t *testing.T) {
			ext, w := steeringAgents(t)
			l := newLab(t, ext)
			labCall(t, l.ada, "PUT", "agent-credentials", hireapi.SaveCredentials{Org: true, Key: "sk-ant-right", Model: hireapi.Model{Provider: "anthropic"}}, nil, 200)
			makeHire(t, l.ada, hireapi.Settings{Name: "ops", KeySaved: true, Model: hireapi.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}})
			stalledOn(t, w, func() { consoleSend(t, l.ada, "ops", "stall once") })
			defer close(w.Resume)
			labCall(t, l.ada, "PUT", "agents/ops", hireapi.Settings{Name: "ops", Key: "sk-ant-right-too", Model: hireapi.Model{Provider: "anthropic", Model: "claude-opus-5-5"}}, nil, 200)
			turn := w.Given()[0]
			code, text := asTurn(t, l, turn, "members", map[string]any{})
			requiretest.That(t, code == http.StatusOK, "the change of model stopped the turn: %d %s", code, text)
			take(l)
			code, _ = asTurn(t, l, turn, "members", map[string]any{})
			requiretest.Equal(t, code, http.StatusForbidden)
		})
	}
}

// Someone removed from the org has no more done for them by a turn their message joined. The turn stops, their message
// is refused, and the hire goes on with what comes next.
func TestATurnStopsWhenSomeoneWhoseMessageJoinedLeaves(t *testing.T) {
	ext, w := steeringAgents(t)
	l := newLab(t, ext)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent
	stalledOn(t, w, func() { consoleSend(t, l.ada, "ops", "stall once") })
	consoleSend(t, l.bob, "ops", "do this")
	tookSteer(t, w, "do this")
	turn := w.Given()[0]
	code, text := asTurn(t, l, turn, "members", map[string]any{})
	requiretest.That(t, code == http.StatusOK, "the turn has no tools: %d %s", code, text)

	labCall(t, l.ada, "DELETE", "people/"+l.bob.me().User.ID, nil, nil, http.StatusNoContent)
	code, _ = asTurn(t, l, turn, "members", map[string]any{})
	requiretest.Equal(t, code, http.StatusForbidden)
	log := &workertest.Log{API: l.srv.URL, Org: "lab", Token: turn.Token}
	code, _ = log.Call("log/open", map[string]any{"turn": turn.ID, "scope": turn.Scope}, nil)
	requiretest.Equal(t, code, http.StatusConflict)

	close(w.Resume)
	waitFor(t, "the turn to be given up", func() bool { return consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	requiretest.That(t, !fixtureHandledOnce(t, l.org, "lab", ops, "do this"), "a removed person's message was answered")
	consoleSend(t, l.ada, "ops", "what comes next")
	waitFor(t, "the next message to be answered", func() bool { return fixtureHandledOnce(t, l.org, "lab", ops, "what comes next") })
}

// A website message its sender pays for is answered where it was sent, and at no other website address.
func TestAPaidWebsiteMessageIsAnsweredThere(t *testing.T) {
	ext, w := steeringAgents(t)
	ext.SenderPlans = true
	s := newFakeSubs()
	w.subs = s
	l := newLab(t, ext)
	made := makeHire(t, l.ada, hireapi.Settings{Name: "team", SenderPlan: true})
	signIn(t, l.ada, s)
	plan := agentapi.WebPlan{Agent: made.Agent, Provider: subChatGPT, Model: subAstra, At: item(*credentials(t, l.ada).Mine, subChatGPT).At}
	ask := func(text string) string {
		var sent agentapi.SendResponse
		labCall(t, l.ada, "POST", "messages", map[string]any{"to": made.Agent, "plan": &plan, "text": text}, &sent, 200)
		return sent.Results[0].Message
	}
	var paid string
	stalledOn(t, w, func() { paid = ask("stall once") })
	defer close(w.Resume)
	other := ask("another one")
	code, text := asTurn(t, l, w.Given()[0], "send", map[string]any{"to": webPrefix + other, "text": "misplaced"})
	requiretest.That(t, code == http.StatusUnprocessableEntity, "answered at another address: %d %s", code, text)
	code, text = asTurn(t, l, w.Given()[0], "send", map[string]any{"to": webPrefix + paid, "text": "the answer"})
	requiretest.That(t, code == http.StatusOK, "not answered where it was sent: %d %s", code, text)
}

// An outbound send tool call checks committed pending messages directly from the store before delivering:
// a newer same-conversation follow-up defers the send with its ID until the worker reports it as seen,
// while a message from elsewhere never blocks the active turn's send.
func TestSendDefersWhenUnseenSameConversationFollowUpCommitted(t *testing.T) {
	ext, w := steeringAgents(t)
	o := staffedOrg(t, ext)
	o.people(t)
	_ = o.ops(t)

	stalledOn(t, w, func() { o.personDM(t, "u_ada", "stall once") })
	turn := w.Given()[0]
	o.personDM(t, "u_ada", "and kill the old agent")
	tookSteer(t, w, "and kill the old agent")

	log := &workertest.Log{API: o.srv.URL, Org: "acme", Token: turn.Token}
	callSend := func(text string, seen []string) (int, struct {
		Text     string   `json:"text"`
		Deferred bool     `json:"deferred"`
		Pending  []string `json:"pending"`
	}) {
		t.Helper()
		payload := map[string]any{
			"tool":  "send",
			"args":  map[string]any{"to": "laptop/cc-00000001", "text": text},
			"turn":  turn.ID,
			"scope": turn.Scope,
		}
		if seen != nil {
			payload["seen"] = seen
		}
		var out struct {
			Text     string   `json:"text"`
			Deferred bool     `json:"deferred"`
			Pending  []string `json:"pending"`
		}
		code, err := log.Call("tool", payload, &out)
		requiretest.NoError(t, err)
		return code, out
	}

	// Worker reports no steered offers placed yet -> server defers send without delivering.
	code, deferred := callSend("stale reply", []string{})
	requiretest.Equal(t, code, 200)
	requiretest.That(t, deferred.Deferred, "expected send to defer when same-conversation follow-up is unseen")
	requiretest.Equal(t, len(deferred.Pending), 1)
	requiretest.Equal(t, o.laptop.sentCount(), 0)

	// What Bob asks changes nothing in the answer to Ada, so once her follow-up is reported as seen, the consolidated
	// send executes cleanly.
	o.personDM(t, "u_bob", "unrelated bob message")
	tookSteer(t, w, "unrelated bob message")
	code, sent := callSend("consolidated reply", deferred.Pending)
	requiretest.Equal(t, code, 200)
	requiretest.That(t, !sent.Deferred, "expected consolidated send not to defer once steerable follow-up is seen")
	requiretest.Equal(t, o.laptop.sentCount(), 1)
	o.laptop.mu.Lock()
	gotText := o.laptop.sent[0].Text
	o.laptop.mu.Unlock()
	requiretest.Equal(t, gotText, "consolidated reply")

	close(w.Resume)
	waitFor(t, "all messages to settle", func() bool { return waiting(o.c) == 0 })
}

// postgresServers starts servers that share one Postgres database, each with a pool of its own.
func postgresServers(t *testing.T) func(*hires.Ext) *org {
	t.Helper()
	if os.Getenv("CONTEXT_DROP_TEST_POSTGRES") == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to run tests against Postgres")
	}
	addr := testDatabase(t)
	return func(ext *hires.Ext) *org {
		st, err := OpenStore(addr)
		requiretest.NoError(t, err)
		st.SetSealKey("token-key")
		t.Cleanup(func() { st.Close() })
		return newOrgOn(t, st, ext)
	}
}

// A follow-up another server commits joins the turn on the server that runs it, which Postgres tells of it.
// services/server/hires tests the worker's connection dropping and what is replayed on the next.
func TestAMessageCommittedOnAnotherServerJoinsTheTurn(t *testing.T) {
	server := postgresServers(t)
	ext, w := steeringAgents(t)
	c := server(ext).join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	stalledOn(t, w, func() { tell(t, c, agent, "stall once") })
	b := server(newAgents(t, "")) // cannot be hosting the turn started before it existed
	var st map[string]map[string]map[string]any
	if err := (host{s: b.server}).UpdateAndSignal(context.Background(), hires.Name, "acme", &st, "hires/acme/ops", func() error {
		ops := st["agents"]["ops"]
		pending := ops["pending"].([]any)
		ops["pending"] = append(pending, map[string]any{"id": "cross", "text": "from the other server", "at": now(), "sender": pending[0].(map[string]any)["sender"]})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tookSteer(t, w, "from the other server")
	close(w.Resume)
	waitFor(t, "both inputs to settle", func() bool { return waiting(c) == 0 })
	requiretest.Equal(t, len(w.Given()), 1)
}
