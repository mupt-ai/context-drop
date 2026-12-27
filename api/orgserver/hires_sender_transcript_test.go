package orgserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestSenderPlanConsoleReadsOnlyOwnReceiptsInCurrentMembership(t *testing.T) {
	ext := newAgents(t, "")
	ext.SenderPlans = true
	worker := fakeWorkerOf(t, ext)
	worker.subs = newFakeSubs()
	l := newLab(t, ext)
	var team consoleAgent
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "team", SenderPlan: true}, &team); code != http.StatusCreated {
		t.Fatalf("create sender-funded hire: HTTP %d", code)
	}
	signIn(t, l.ada, worker.subs)
	signIn(t, l.bob, worker.subs)
	machine := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)

	send := func(b *browser, text, key string, turn int) {
		t.Helper()
		in := map[string]string{"text": text, "provider": subChatGPT, "model": subAstra, "use_plan": team.Agent}
		if code := b.call("POST", "agents/team/messages?org=lab", true, in, nil); code != http.StatusAccepted {
			t.Fatalf("send %q: HTTP %d", text, code)
		}
		if _, got := givenKey(t, worker, turn); got != key {
			t.Fatalf("turn %d did not use its sender's synthetic sign-in", turn)
		}
		waitFor(t, "the paid receipt to settle", func() bool { return consoleAgents(t, l.ada)["team"].Waiting == 0 })
	}
	read := func(b *browser, want int) []pool.Entry {
		t.Helper()
		var got pool.ReadResult
		if code := b.call("POST", "read?org=lab", true, map[string]string{"id": team.Agent}, &got); code != want {
			t.Fatalf("console read: HTTP %d, want %d", code, want)
		}
		return got.Entries
	}
	check := func(entries []pool.Entry, own, private []string) {
		t.Helper()
		for _, text := range own {
			n := 0
			for _, e := range entries {
				if e.Type == "assistant" && e.Text == "handled: "+text {
					n++
				}
			}
			if n != 1 {
				t.Errorf("own paid answer for %q appeared %d times, want once; entries: %+v", text, n, entries)
			}
		}
		raw, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range private {
			if strings.Contains(string(raw), text) {
				t.Errorf("read disclosed another authority's private input or output %q: %s", text, raw)
			}
		}
	}

	const adaFirst, bobFirst, adaSecond, bobNew = "alpha-first paid reply", "beta-old paid reply", "alpha-second paid reply", "beta-new paid reply"
	send(l.ada, adaFirst, "at-1", 0)
	send(l.bob, bobFirst, "at-2", 1)
	send(l.ada, adaSecond, "at-1", 2)
	check(read(l.ada, http.StatusOK), []string{adaFirst, adaSecond}, []string{bobFirst})
	check(read(l.bob, http.StatusOK), []string{bobFirst}, []string{adaFirst, adaSecond})

	// Signing out of the subscription stops future spend, not reads of paid
	// receipts by the same signed-in console member and membership epoch.
	if code := l.ada.call("DELETE", "agent-credentials/mine/"+subChatGPT+"?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("disconnect Ada's provider: HTTP %d", code)
	}
	check(read(l.ada, http.StatusOK), []string{adaFirst, adaSecond}, []string{bobFirst})
	check(read(l.bob, http.StatusOK), []string{bobFirst}, []string{adaFirst, adaSecond})

	var bobID string
	for _, person := range l.state(l.ada).People {
		if person.Name == "Bob" {
			bobID = person.ID
		}
	}
	if bobID == "" {
		t.Fatal("the test org has no Bob")
	}
	if code := l.ada.call("DELETE", "people/"+bobID+"?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("revoke Bob's membership: HTTP %d", code)
	}
	read(l.bob, http.StatusForbidden)
	var invite struct{ URL string }
	if code := l.ada.call("POST", "people/invite?org=lab", true, nil, &invite); code != http.StatusCreated {
		t.Fatalf("invite Bob again: HTTP %d", code)
	}
	if code := l.bob.call("POST", "join/"+path.Base(invite.URL), true, nil, nil); code != http.StatusOK {
		t.Fatalf("rejoin Bob: HTTP %d", code)
	}
	check(read(l.bob, http.StatusOK), nil, []string{adaFirst, adaSecond, bobFirst})
	signIn(t, l.bob, worker.subs)
	send(l.bob, bobNew, "at-3", 3)
	check(read(l.bob, http.StatusOK), []string{bobNew}, []string{adaFirst, adaSecond, bobFirst})
	check(read(l.ada, http.StatusOK), []string{adaFirst, adaSecond}, []string{bobFirst, bobNew})

	generic, err := machine.Read(t.Context(), team.Agent, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check(generic.Entries, nil, []string{adaFirst, adaSecond, bobFirst, bobNew})
	if got := len(worker.Given()); got != 4 {
		t.Fatalf("transcript or credential changes dispatched more paid work: %d turns", got)
	}
}

func TestPaidTranscriptLogRequiresCurrentConsoleReaderAndIsReadOnly(t *testing.T) {
	ext := newAgents(t, "")
	ext.SenderPlans = true
	worker := fakeWorkerOf(t, ext)
	worker.subs = newFakeSubs()
	l := newLab(t, ext)
	var team consoleAgent
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "team", SenderPlan: true}, &team); code != http.StatusCreated {
		t.Fatalf("create sender-funded hire: HTTP %d", code)
	}
	signIn(t, l.ada, worker.subs)
	const marker = "Ada's paid journal entry"
	in := map[string]string{"text": marker, "provider": subChatGPT, "model": subAstra, "use_plan": team.Agent}
	if code := l.ada.call("POST", "agents/team/messages?org=lab", true, in, nil); code != http.StatusAccepted {
		t.Fatalf("send paid input: HTTP %d", code)
	}
	givenKey(t, worker, 0)
	waitFor(t, "the paid receipt to settle", func() bool { return consoleAgents(t, l.ada)["team"].Waiting == 0 })
	turn := worker.Given()[0]
	if turn.Scope == "" || turn.Token == "" {
		t.Fatal("fake worker did not receive scoped authority")
	}

	member := func(name string) (id, since string) {
		t.Helper()
		if err := l.server.store.db.QueryRow(`SELECT m.user_id, m.added_at FROM org_members m JOIN users u ON u.id = m.user_id WHERE m.org = ? AND u.name = ?`, "lab", name).Scan(&id, &since); err != nil {
			t.Fatal(err)
		}
		return id, since
	}
	adaID, adaEpoch := member("Ada Lovelace")
	bobID, bobEpoch := member("Bob")
	key := l.makeKeyTo(l.ada, "synthetic key", canMessage)
	type access struct {
		Scope        string `json:"scope"`
		Reader       string `json:"reader"`
		ReaderSince  string `json:"reader_since"`
		ReaderSource string `json:"reader_source,omitempty"`
	}
	call := func(t *testing.T, path string, in any, want int) []byte {
		t.Helper()
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, l.srv.URL+"/v1/lab/agents/log/"+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+turn.Token)
		req.Header.Set("Content-Type", "application/json")
		res, err := l.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != want {
			t.Fatalf("log/%s: HTTP %d, want %d: %s", path, res.StatusCode, want, body)
		}
		if want != http.StatusOK && bytes.Contains(body, []byte(marker)) {
			t.Fatal("denial disclosed the paid journal")
		}
		return body
	}
	own := access{Scope: turn.Scope, Reader: adaID, ReaderSince: adaEpoch}
	before := call(t, "open", own, http.StatusOK)
	var opened struct {
		Entries []struct{ Seq int64 }
	}
	if err := json.Unmarshal(before, &opened); err != nil || len(opened.Entries) == 0 || !bytes.Contains(before, []byte(marker)) {
		t.Fatalf("own receipt not in journal: %s (%v)", before, err)
	}
	for _, tt := range []struct {
		name string
		edit func(*access)
	}{
		{"wrong reader", func(a *access) { a.Reader, a.ReaderSince = bobID, bobEpoch }},
		{"no reader", func(a *access) { a.Reader, a.ReaderSince = "", "" }},
		{"wrong scope", func(a *access) { a.Scope = "not-an-indexed-scope" }},
		{"machine source", func(a *access) { a.ReaderSource = "machine/synthetic-host" }},
		{"own messaging key", func(a *access) { a.ReaderSource = "org-api/" + key.ID }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			attempt := own
			tt.edit(&attempt)
			call(t, "open", attempt, http.StatusConflict)
		})
	}
	call(t, "commit", struct {
		access
		Seq  int64  `json:"seq"`
		ID   string `json:"id"`
		Data string `json:"data"`
	}{own, opened.Entries[len(opened.Entries)-1].Seq + 1, "forbidden-write", "{}"}, http.StatusConflict)
	if after := call(t, "open", own, http.StatusOK); !bytes.Equal(after, before) {
		t.Fatal("denied journal calls changed the paid receipt")
	}

	// Change membership without replacing the index: it still matches the old
	// reader envelope, so only the live membership check can deny that read.
	const rejoinedEpoch = "2001-01-01T00:00:00Z"
	if _, err := l.server.store.db.Exec(`UPDATE org_members SET added_at = ? WHERE org = ? AND user_id = ?`, rejoinedEpoch, "lab", adaID); err != nil {
		t.Fatal(err)
	}
	call(t, "open", own, http.StatusConflict)
	own.ReaderSince = rejoinedEpoch
	call(t, "open", own, http.StatusConflict)
}
