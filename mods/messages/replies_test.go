package messages_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/mods/messages/api"
)

func TestOrdinaryMessageFollowups(t *testing.T) {
	db := retryDatabase(t, false)
	var notices atomic.Int32
	r, stop := retryRelay(t, db, "primary", &notices)
	from, to := retryClient{r, "person:sender"}, retryClient{r, "person:recipient"}
	mustSend := func(in api.SendInput) api.Message {
		t.Helper()
		rows, err := api.Send(from, in)
		if err != nil || len(rows) != 1 {
			t.Fatalf("expected one send, got %+v (%v)", rows, err)
		}
		return rows[0]
	}
	in := api.SendInput{To: to.id, Body: "Can you send updates?", ClientID: "0123456789abcdef0123456789abcdef"}
	parent := mustSend(in)
	first, err := api.Reply(to, api.ReplyInput{ID: parent.ID, Body: "started"})
	if err != nil {
		t.Fatal(err)
	}
	stop()
	r, _ = retryRelay(t, db, "primary", &notices)
	from.relay, to.relay = r, r
	file := api.Upload{Name: "status.txt", Data: "b2s="}
	followup := api.ReplyInput{ID: parent.ID, Body: "status update", Attachments: []api.Upload{file}}
	for _, wrong := range []retryClient{from, {r, "agent:recipient"}} {
		_, err := api.Reply(wrong, followup)
		assertReplyNotFound(t, err)
	}
	const count = 17 // More than even the largest explicit ask budget.
	var wg sync.WaitGroup
	ids := map[string]bool{first.ID: true}
	start := make(chan struct{})
	for range count {
		wg.Go(func() {
			<-start
			m, err := api.Reply(to, followup)
			if err != nil || m.ParentID != parent.ID || m.From != to.id || m.To != from.id || m.Body != followup.Body || m.ReplyBounded {
				t.Errorf("expected a distinct private follow-up, got %+v (%v)", m, err)
			}
		})
	}
	close(start)
	wg.Wait()
	page, err := api.List(from, api.ListInput{After: first.ID, Limit: new(16)})
	if err != nil || len(page) != 16 {
		t.Fatalf("expected paged follow-ups after restart, got %d (%v)", len(page), err)
	}
	tail, err := api.List(from, api.ListInput{After: page[len(page)-1].ID})
	if err != nil || len(tail) != count-len(page) {
		t.Fatalf("expected remaining follow-ups, got %d (%v)", len(tail), err)
	}
	for _, m := range append(page, tail...) {
		if m.ParentID != parent.ID || ids[m.ID] {
			t.Fatalf("expected a unique reply to the same parent, got %+v", m)
		}
		ids[m.ID] = true
	}
	got, err := api.Download(from, api.DownloadInput{ID: tail[0].ID})
	if err != nil || got != file {
		t.Fatalf("reply attachment: %+v (%v)", got, err)
	}
	_, err = api.Download(retryClient{r, "agent:recipient"}, api.DownloadInput{ID: tail[0].ID})
	assertReplyNotFound(t, err)
	if replay := mustSend(in); replay.ID != parent.ID || !replay.CreatedAt.Equal(parent.CreatedAt) || replay.ReplyBounded || replay.ReplyCount != count+1 || notices.Load() != count+2 {
		t.Fatalf("keyed original with follow-ups: %+v, wakeups %d", replay, notices.Load())
	}
	// A follow-up can itself receive ordinary replies from its recipient.
	for _, body := range []string{"thanks", "please keep going"} {
		m, err := api.Reply(from, api.ReplyInput{ID: first.ID, Body: body})
		if err != nil || m.ParentID != first.ID || m.To != to.id || m.Depth != 2 {
			t.Fatalf("ordinary reply to a reply: %+v (%v)", m, err)
		}
	}
}

func assertReplyNotFound(t *testing.T, err error) {
	t.Helper()
	var e *core.Error
	if !errors.As(err, &e) || e.Code != "not_found" {
		t.Fatalf("expected not_found, got %v", err)
	}
}
