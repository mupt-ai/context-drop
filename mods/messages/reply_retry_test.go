package messages_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/mods/messages/api"
)

func TestReplyRetry(t *testing.T) {
	t.Run("default", func(t *testing.T) { testReplyRetry(t, false) })
	t.Run("repeatable_read", func(t *testing.T) { testReplyRetry(t, true) })
}

func testReplyRetry(t *testing.T, repeatableRead bool) {
	db := retryDatabase(t, repeatableRead)
	var notices atomic.Int32
	left, stopLeft := retryRelay(t, db, "primary", &notices)
	right, stopRight := retryRelay(t, db, "primary", &notices)
	const alice, bob, cara = "person:alice", "person:bob", "person:cara"
	ask := func(from retryClient, to string) string {
		t.Helper()
		rows, err := api.Ask(from, api.AskInput{To: to, Body: "Ready?"})
		if err != nil || len(rows) != 1 {
			t.Fatalf("ask: %+v (%v)", rows, err)
		}
		return rows[0].ID
	}
	in := api.ReplyInput{ID: ask(retryClient{left, alice}, bob), Body: "yes", ClientID: "0123456789abcdef0123456789abcdef", Attachments: []api.Upload{{Name: "a.txt", Data: "aGk="}}}
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]api.Message, 12)
	for i := range results {
		c := retryClient{[]*core.Runtime{left, right}[i%2], bob}
		wg.Go(func() {
			<-start
			m, err := api.Reply(c, in)
			if err != nil {
				t.Error(err)
			}
			results[i] = m
		})
	}
	close(start)
	wg.Wait()
	stopLeft()
	stopRight()
	reopened, _ := retryRelay(t, db, "primary", &notices)
	b := retryClient{reopened, bob}
	replay, err := api.Reply(b, in)
	if err != nil || replay.ID == "" || replay.ParentID != in.ID || replay.From != bob || replay.To != alice || !replay.ReplyBounded {
		t.Fatalf("restart replay: %+v (%v)", replay, err)
	}
	for _, m := range results {
		if m.ID != replay.ID || !m.CreatedAt.Equal(replay.CreatedAt) {
			t.Fatalf("different result: %+v vs %+v", m, replay)
		}
	}
	_, err = api.Reply(b, api.ReplyInput{ID: in.ID, Body: in.Body})
	assertReplyNotFound(t, err)
	rows, err := api.List(b, api.ListInput{})
	if err != nil || len(rows) != 2 || rows[0].ReplyCount != 1 || notices.Load() != 2 {
		t.Fatalf("expected one ask and one reply: %+v (%v), notices %d", rows, err, notices.Load())
	}
	conflict := func(err error) {
		t.Helper()
		var e *core.Error
		if !errors.As(err, &e) || e.Code != "conflict" {
			t.Fatalf("expected conflict, got %v", err)
		}
	}
	changed := in
	changed.Body += "!"
	_, err = api.Reply(b, changed)
	conflict(err)
	changed = in
	changed.Attachments = []api.Upload{{Name: "a.txt", Data: "eXo="}}
	_, err = api.Reply(b, changed)
	conflict(err)
	changed = in
	changed.ID = ask(retryClient{reopened, alice}, bob)
	_, err = api.Reply(b, changed)
	conflict(err)
	direct := api.SendInput{To: alice, Body: in.Body, Attachments: in.Attachments, ClientID: in.ClientID}
	_, err = api.Send(b, direct)
	conflict(err)
	direct.ClientID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err = api.Send(b, direct); err != nil {
		t.Fatal(err)
	}
	changed.ClientID = direct.ClientID
	_, err = api.Reply(b, changed)
	conflict(err)
	changed.ClientID = ""
	if _, err = api.Reply(b, changed); err != nil || notices.Load() != 5 {
		t.Fatalf("conflicts spent budget or notified: %v, notices %d", err, notices.Load())
	}
	other, _ := retryRelay(t, db, "other", &notices)
	for _, scope := range []struct {
		relay    *core.Runtime
		from, to string
	}{{other, alice, bob}, {reopened, alice, cara}, {reopened, cara, bob}} {
		client := retryClient{scope.relay, scope.to}
		independent := in
		if scope.relay != reopened || scope.to != bob {
			_, err = api.Reply(client, in)
			assertReplyNotFound(t, err)
		}
		independent.ID = ask(retryClient{scope.relay, scope.from}, scope.to)
		m, err := api.Reply(client, independent)
		if err != nil || m.ID == replay.ID || m.ParentID != independent.ID {
			t.Fatalf("key crossed scope: %+v (%v)", m, err)
		}
	}
}
