package orgserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/workertest"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// senderPlanLab is a lab whose hire, team, each member pays for with their own subscription.
func senderPlanLab(t *testing.T) (lab, *fakeWorker, consoleAgent) {
	t.Helper()
	ext, worker := steeringAgents(t)
	ext.SenderPlans = true
	worker.subs = newFakeSubs()
	l := newLab(t, ext)
	return l, worker, makeHire(t, l.ada, hireapi.Settings{Name: "team", SenderPlan: true})
}

// paidSend has b message team on their own ChatGPT plan.
func paidSend(t *testing.T, b *browser, team consoleAgent, text string) {
	t.Helper()
	in := map[string]string{"text": text, "provider": subChatGPT, "model": subAstra, "use_plan": team.Agent}
	requiretest.Equal(t, b.call("POST", "agents/team/messages?org=lab", true, in, nil), http.StatusAccepted)
}

// Each console sender's verified identity and current membership select their own conversation, whether the org or
// the sender pays for the hire. Reading one shows no other's, and joining again shows none of the old one.
func TestConsoleReadsOnlyOwnConversationInCurrentMembership(t *testing.T) {
	t.Run("org pays", func(t *testing.T) {
		ext := newAgents(t, "")
		l := newLab(t, ext)
		team := makeHire(t, l.ada, hireapi.Settings{Name: "team", Key: "sk-ant-right"})
		changeAgentsState(t, l, func(st map[string]any) {
			st["agents"].(map[string]any)["team"].(map[string]any)["permissions"].(map[string]any)["private_history"] = false
		})
		readsOnlyOwn(t, l, fakeWorkerOf(t, ext), team, func(b *browser, text string) { consoleSend(t, b, "team", text) })
	})
	t.Run("sender pays", func(t *testing.T) {
		l, worker, team := senderPlanLab(t)
		readsOnlyOwn(t, l, worker, team, func(b *browser, text string) {
			signIn(t, b, worker.subs)
			paidSend(t, b, team, text)
		})
	})
}

func readsOnlyOwn(t *testing.T, l lab, worker *fakeWorker, team consoleAgent, sendAs func(*browser, string)) {
	t.Helper()
	machine := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	turns := 0
	send := func(b *browser, text string) {
		t.Helper()
		sendAs(b, text)
		turns++
		waitFor(t, text+" to be answered", func() bool { return len(worker.Given()) == turns && consoleAgents(t, l.ada)["team"].Waiting == 0 })
		got := worker.Given()[turns-1].Text
		requiretest.That(t, strings.HasPrefix(got, `<message source="web"`) && strings.Contains(got, `sender="`+b.me().User.ID+`"`) && strings.Contains(got, `reply_to="console"`) && !strings.Contains(got, "<parent>"), "web metadata: %s", got)
	}
	const adaFirst, bobOld, adaSecond, bobNew = "alpha-first", "beta-old", "alpha-second", "beta-new"
	// check wants each of own answered once in entries, and no other message in them.
	check := func(entries []agentapi.Entry, own ...string) {
		t.Helper()
		for _, e := range entries {
			requiretest.That(t, !strings.Contains(e.Text, "<message "), "model metadata exposed: %s", e.Text)
		}
		raw, err := json.Marshal(entries)
		requiretest.NoError(t, err)
		for _, text := range own {
			if n := strings.Count(string(raw), "handled: "+text); n != 1 {
				t.Errorf("own answer for %q appeared %d times, want once: %s", text, n, raw)
			}
		}
		for _, text := range []string{adaFirst, bobOld, adaSecond, bobNew} {
			if strings.Contains(string(raw), text) && !strings.Contains(strings.Join(own, " "), text) {
				t.Errorf("read disclosed %q: %s", text, raw)
			}
		}
	}
	read := func(b *browser, want int) []agentapi.Entry {
		t.Helper()
		var got agentapi.ReadResult
		requiretest.Equal(t, b.call("POST", "read?org=lab", true, map[string]string{"id": team.Agent}, &got), want)
		return got.Entries
	}

	send(l.ada, adaFirst)
	send(l.bob, bobOld)
	send(l.ada, adaSecond)
	if team.SenderPlan {
		// Signing out of the subscription stops future spend, not reads of what it paid for.
		requiretest.Equal(t, l.ada.call("DELETE", "agent-credentials/mine/"+subChatGPT+"?org=lab", true, nil, nil), http.StatusOK)
	}
	check(read(l.ada, http.StatusOK), adaFirst, adaSecond)
	check(read(l.bob, http.StatusOK), bobOld)

	var bobID string
	for _, person := range l.state(l.ada).People {
		if person.Name == "Bob" {
			bobID = person.ID
		}
	}
	requiretest.Equal(t, l.ada.call("DELETE", "people/"+bobID+"?org=lab", true, nil, nil), http.StatusNoContent)
	read(l.bob, http.StatusForbidden)
	var invite struct{ URL string }
	requiretest.Equal(t, l.ada.call("POST", "people/invite?org=lab", true, nil, &invite), http.StatusCreated)
	requiretest.Equal(t, l.bob.call("POST", "join/"+path.Base(invite.URL), true, nil, nil), http.StatusOK)
	check(read(l.bob, http.StatusOK))
	send(l.bob, bobNew)
	check(read(l.bob, http.StatusOK), bobNew)
	check(read(l.ada, http.StatusOK), adaFirst, adaSecond)
	generic, err := machine.Read(t.Context(), team.Agent, agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	check(generic.Entries)
}

func TestPaidTranscriptLogRequiresCurrentConsoleReaderAndIsReadOnly(t *testing.T) {
	l, worker, team := senderPlanLab(t)
	signIn(t, l.ada, worker.subs)
	const marker = "Ada's paid journal entry"
	paidSend(t, l.ada, team, marker)
	waitFor(t, "the paid receipt to settle", func() bool { return len(worker.Given()) == 1 && consoleAgents(t, l.ada)["team"].Waiting == 0 })
	turn := worker.Given()[0]

	member := func(name string) (id, since string) {
		t.Helper()
		if err := l.server.store.db.QueryRow(`SELECT m.user_id, m.added_at FROM org_members m JOIN users u ON u.id = m.user_id WHERE m.org = 'lab' AND u.name = ?`, name).Scan(&id, &since); err != nil {
			t.Fatal(err)
		}
		return id, since
	}
	adaID, adaEpoch := member("Ada Lovelace")
	bobID, bobEpoch := member("Bob")
	key := l.makeKeyTo(l.ada, "synthetic key", canMessage)
	own := workertest.Log{API: l.srv.URL, Org: "lab", Token: turn.Token, Scope: turn.Scope, Reader: adaID, ReaderSince: adaEpoch}
	open := func(as workertest.Log, want int) json.RawMessage {
		t.Helper()
		var body json.RawMessage
		code, err := as.Call("log/open", map[string]string{"scope": as.Scope, "reader": as.Reader, "reader_since": as.ReaderSince, "reader_source": as.ReaderSource}, &body)
		requiretest.That(t, code == want && !(err != nil && strings.Contains(err.Error(), marker)), "opening the journal: HTTP %d, want %d: %v", code, want, err)
		return body
	}
	before := open(own, http.StatusOK)
	var opened struct{ Entries []struct{ Seq int64 } }
	if err := json.Unmarshal(before, &opened); err != nil || len(opened.Entries) == 0 || !bytes.Contains(before, []byte(marker)) {
		t.Fatalf("own receipt not in journal: %s (%v)", before, err)
	}
	for name, edit := range map[string]func(*workertest.Log){
		"wrong reader":      func(a *workertest.Log) { a.Reader, a.ReaderSince = bobID, bobEpoch },
		"no reader":         func(a *workertest.Log) { a.Reader, a.ReaderSince = "", "" },
		"wrong scope":       func(a *workertest.Log) { a.Scope = "not-an-indexed-scope" },
		"machine source":    func(a *workertest.Log) { a.ReaderSource = "machine/synthetic-host" },
		"own messaging key": func(a *workertest.Log) { a.ReaderSource = "org-api/" + key.ID },
	} {
		t.Run(name, func(t *testing.T) {
			attempt := own
			edit(&attempt)
			open(attempt, http.StatusConflict)
		})
	}
	commit := map[string]any{"scope": own.Scope, "reader": adaID, "reader_since": adaEpoch, "seq": opened.Entries[len(opened.Entries)-1].Seq + 1, "id": "forbidden-write", "data": "{}"}
	if code, _ := own.Call("log/commit", commit, nil); code != http.StatusConflict {
		t.Fatalf("a reader's commit: HTTP %d", code)
	}
	if after := open(own, http.StatusOK); !bytes.Equal(after, before) {
		t.Fatal("denied journal calls changed the paid receipt")
	}

	// Change membership without replacing the index: it still matches the old
	// Reader envelope, so only the live membership check can deny that read.
	const rejoinedEpoch = "2001-01-01T00:00:00Z"
	rejoined(t, l, "Ada Lovelace", rejoinedEpoch)
	open(own, http.StatusConflict)
	own.ReaderSince = rejoinedEpoch
	open(own, http.StatusConflict)
}
