package messages_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages"
	"contextdrop.dev/context-drop/mods/messages/api"
	"contextdrop.dev/context-drop/mods/storage"
	"github.com/jackc/pgx/v5"
)

func TestGroupSendHistory(t *testing.T) {
	const org, sender, bob, cara, dan = "primary", "person:sender", "person:bob", "person:cara", "person:dan"
	const body = "same text"
	db := retryDatabase(t, false)
	old := seedOldCopies(t, db, org, sender, body, bob, cara)
	r, stop := messageRelay(t, db, org, messages.Config{Resolve: func(_ modkit.Context, address string) ([]string, error) {
		switch address {
		case "group:team":
			return []string{sender, bob, cara}, nil
		case "group:other":
			return []string{sender, bob, dan}, nil
		default:
			return nil, &modkit.Error{Code: "not_found"}
		}
	}})
	from := retryClient{r, sender}
	send := func(to string, want ...string) []api.SavedCopy {
		t.Helper()
		rows, err := api.Send(from, api.SendInput{To: to, Body: body})
		if err != nil || len(rows) != len(want) {
			t.Fatalf("send to %s: %+v (%v)", to, rows, err)
		}
		out := make([]api.SavedCopy, len(rows))
		for i, row := range rows {
			if row.From != sender || row.To != want[i] || row.ID == "" {
				t.Fatalf("send to %s returned wrong copy: %+v", to, row)
			}
			out[i] = api.SavedCopy{ID: row.ID, To: row.To}
		}
		return out
	}
	first := send("group:team", bob, cara)
	second := send("group:team", bob, cara)
	other := send("group:other", bob, dan)
	direct := send(bob, bob)
	ask, err := api.Ask(from, api.AskInput{To: "group:team", Body: body})
	if err != nil || len(ask) != 3 || ask[0].To != sender || ask[1].To != bob || ask[2].To != cara {
		t.Fatalf("group ask omitted or reordered copies: %+v (%v)", ask, err)
	}
	stop()

	// A fresh relay/pool with no group resolver at all can reopen the exact
	// committed copies from either anchor. No roster or send response is cached.
	r, _ = messageRelay(t, db, org, messages.Config{})
	from = retryClient{r, sender}
	in := retryClient{r, bob}
	batches := [][]api.SavedCopy{first, second, other}
	for _, want := range batches {
		for _, anchor := range want {
			rows, err := api.GroupBatch(from, anchor.ID)
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("reopening %s: got %+v (%v), want %+v", anchor.ID, rows, err, want)
			}
		}
	}

	// Assert the actual optional JSON marker, including absence on incoming
	// rows visible to the recipient. Every expected UUID comes from a send or
	// the old schema, not the read under test.
	type historyCopy struct {
		ID            string     `json:"id"`
		To            string     `json:"to"`
		HasGroupBatch *bool      `json:"has_group_batch"`
		DeliveredAt   *time.Time `json:"delivered_at"`
		ReadAt        *time.Time `json:"read_at"`
	}
	history, err := modkit.Invoke[[]historyCopy](from, api.ListMethod, api.ListInput{Limit: new(16)})
	wantIDs := slices.Clone(old)
	for _, copies := range append(batches, direct) {
		for _, c := range copies {
			wantIDs = append(wantIDs, c.ID)
		}
	}
	for _, a := range ask {
		wantIDs = append(wantIDs, a.ID)
	}
	if err != nil || len(history) != len(wantIDs) {
		t.Fatalf("unexpected sender history: %+v (%v)", history, err)
	}
	for i, h := range history {
		group := i >= len(old) && i < len(old)+len(first)+len(second)+len(other)
		if h.ID != wantIDs[i] {
			t.Fatalf("sender history row %d: got %s, want %s", i, h.ID, wantIDs[i])
		}
		if group && (h.HasGroupBatch == nil || !*h.HasGroupBatch || h.To == sender) || !group && h.HasGroupBatch != nil {
			t.Fatalf("unexpected outgoing batch marker/address: %+v (group %v)", h, group)
		}
	}
	incoming, err := modkit.Invoke[[]historyCopy](in, api.ListMethod, api.ListInput{})
	wantIncoming := []string{old[0], first[0].ID, second[0].ID, other[0].ID, direct[0].ID, ask[1].ID}
	if err != nil || len(incoming) != len(wantIncoming) {
		t.Fatalf("unexpected recipient history: %+v (%v)", incoming, err)
	}
	for i, h := range incoming {
		if h.ID != wantIncoming[i] || h.HasGroupBatch != nil {
			t.Fatalf("recipient history disclosed batch provenance or another copy: %+v", h)
		}
		if h.DeliveredAt != nil || h.ReadAt != nil {
			t.Fatalf("reopening sender history changed recipient receipts: %+v", h)
		}
	}
	self, err := api.Inbox(from, api.ListInput{})
	if err != nil || len(self) != 1 || self[0].ID != ask[0].ID {
		t.Fatalf("sender inbox should contain only the ask: %+v (%v)", self, err)
	}
	reply := api.ReplyInput{ID: ask[1].ID, Body: "yes", ClientID: "0123456789abcdef0123456789abcdef"}
	answer, err := api.Reply(in, reply)
	if err != nil || !answer.ReplyBounded || answer.To != sender || answer.ParentID != ask[1].ID {
		t.Fatalf("bounded group reply: %+v (%v)", answer, err)
	}
	replay, err := api.Reply(in, reply)
	if err != nil || replay.ID != answer.ID {
		t.Fatalf("bounded reply retry: %+v (%v)", replay, err)
	}
	reply.ClientID = ""
	_, err = api.Reply(in, reply)
	assertReplyNotFound(t, err)

	foreign, _ := messageRelay(t, db, "other-org", messages.Config{})
	for _, neg := range []struct {
		name string
		c    retryClient
		id   string
	}{
		{"recipient's own copy", in, first[0].ID},
		{"recipient's sibling copy", in, first[1].ID},
		{"unrelated person", retryClient{r, "person:outsider"}, first[0].ID},
		{"sender in another org", retryClient{foreign, sender}, first[0].ID},
		{"pre-upgrade copy", from, old[0]},
		{"direct copy", from, direct[0].ID},
		{"bounded ask copy", from, ask[1].ID},
		{"reply copy", in, answer.ID},
	} {
		t.Run(neg.name, func(t *testing.T) {
			_, err := api.GroupBatch(neg.c, neg.id)
			assertReplyNotFound(t, err)
		})
	}
}

// Start real storage at the pre-batch schema version, write ordinary copies
// as the old writer did, then let messageRelay upgrade the same namespace.
func seedOldCopies(t *testing.T, db, org, sender, body string, recipients ...string) []string {
	t.Helper()
	old := storage.Postgres(db, org, storage.Schema{Mod: api.Name, Migrations: messages.Migrations()[:6]})
	if err := old.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer old.Stop()
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var ids []string
	for _, to := range recipients {
		var id string
		if err := conn.QueryRow(t.Context(), `INSERT INTO `+storage.SchemaName(org, api.Name)+`.messages
 (kind, "from", invoker, "to", body) VALUES ('send', $1, $1, $2, $3) RETURNING id`, sender, to, body).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}
