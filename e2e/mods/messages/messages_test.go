package messages_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages"
	"contextdrop.dev/context-drop/mods/messages/api"
	"contextdrop.dev/context-drop/mods/storage"
)

// Exercise the typed clients through the relay's HTTP handler and real Postgres.
type client struct {
	relay *core.Runtime
	id    string
}

func (c client) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	b, err := json.Marshal(core.Request{Name: name, Input: input})
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+c.id)
	rec := httptest.NewRecorder()
	c.relay.ServeHTTP(rec, req)
	var out core.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, out.Error
	}
	return out.Result, nil
}

func start(t *testing.T, db, ns string, cfg messages.Config) (*core.Runtime, func()) {
	t.Helper()
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			return core.Identity{Namespace: ns, ID: token}, nil
		},
		Authorize: func(_ context.Context, _ core.Identity, a core.Access) bool {
			return a.Owner.ID != "storage" || (len(a.Via) > 0 && a.Via[len(a.Via)-1].ID == api.Name)
		},
	})
	h := modkit.NewHost(r, ns)
	stop := sync.OnceFunc(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
		r.Close()
	})
	t.Cleanup(stop)
	forward := modkit.Definition{
		Name: "forward", Requires: map[string]string{api.Name: "1.0.0"}, Permissions: []string{api.SendMethod},
		Methods: map[string]modkit.Method{
			"send": modkit.Handle("Forward as caller", func(ctx modkit.Context, in api.SendInput) ([]api.Message, error) { return api.Send(ctx, in) }),
		},
	}
	if err := h.Install(storage.Postgres(db, ns, storage.Schema{Mod: api.Name, Migrations: messages.Migrations(), Statements: messages.Statements()}), messages.New(cfg), forward); err != nil {
		t.Fatal(err)
	}
	return r, stop
}

func reject(t *testing.T, err error, code string) {
	t.Helper()
	var e *core.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func page(t *testing.T, c client, inbox bool, in api.ListInput, count int) []api.Message {
	t.Helper()
	fetch := api.List
	if inbox {
		fetch = api.Inbox
	}
	rows, err := fetch(c, in)
	if err != nil || rows == nil || len(rows) != count {
		t.Fatalf("%s inbox=%v want %d, got %+v (%v)", c.id, inbox, count, rows, err)
	}
	return rows
}

const (
	sender = "machine:one"
	person = "person:two"
	agent  = "agent:two"
)

func TestOfflineDelivery(t *testing.T) {
	db := demo.FreshDatabase(t)
	var notices []messages.Notification
	cfg := messages.Config{
		Resolve: func(ctx modkit.Context, address string) ([]string, error) {
			if address != "group:team" || ctx.Caller().ID != sender {
				return nil, &modkit.Error{Code: "denied", Message: "unknown group"}
			}
			return []string{person, agent, person}, nil
		},
		Notify: func(_ context.Context, n messages.Notification) error {
			notices = append(notices, n)
			return errors.New("offline")
		},
	}
	r, stop := start(t, db, "primary", cfg)
	from := client{r, sender}
	_, err := from.Invoke(api.SendMethod, json.RawMessage(`{"to":"person:two","body":"hi","from":"agent:two"}`))
	reject(t, err, "invalid_input")
	_, err = api.Send(client{r, "unknown"}, api.SendInput{To: agent, Body: "hi"})
	reject(t, err, "denied")
	_, err = api.Send(client{r, agent}, api.SendInput{To: "group:team", Body: "hi"})
	reject(t, err, "denied")
	copies, err := modkit.Invoke[[]api.Message](from, "forward.send", api.SendInput{To: "group:team", Body: "Hello '世界'"})
	if err != nil || len(copies) != 2 || copies[0].ID == copies[1].ID {
		t.Fatal(copies, err)
	}
	for i, to := range []string{person, agent} {
		m := copies[i]
		if m.From != sender || m.Invoker != "forward" || m.To != to || m.Kind != "send" || m.MaxReplies != 1 || m.CreatedAt.IsZero() || m.Body != "Hello '世界'" {
			t.Fatal(m)
		}
	}
	direct, err := api.Send(from, api.SendInput{To: person, Body: "second"})
	if err != nil || len(direct) != 1 || direct[0].Invoker != sender {
		t.Fatal(direct, err)
	}
	first, second := copies[0].ID, direct[0].ID
	want := []messages.Notification{{Namespace: "primary", To: person, ID: first}, {Namespace: "primary", To: agent, ID: copies[1].ID}, {Namespace: "primary", To: person, ID: second}}
	if !slices.Equal(notices, want) {
		t.Fatal(notices)
	}
	stop()

	other, _ := start(t, db, "other", messages.Config{})
	page(t, client{other, person}, false, api.ListInput{}, 0)
	_, err = api.Read(client{other, person}, first)
	reject(t, err, "not_found")
	r, _ = start(t, db, "primary", messages.Config{})
	human, bot := client{r, person}, client{r, agent}
	from = client{r, sender}
	all := api.ListInput{}
	page(t, client{r, "key:two"}, false, all, 0)
	if got := page(t, bot, true, all, 1)[0]; got.ID != copies[1].ID {
		t.Fatal(got)
	}
	for _, c := range []client{bot, from} {
		_, err = api.Read(c, first)
		reject(t, err, "not_found")
		_, err = api.Reply(c, api.ReplyInput{ID: first, Body: "no"})
		reject(t, err, "not_found")
	}
	page(t, human, false, api.ListInput{After: copies[1].ID}, 0)
	if got := page(t, human, false, all, 2)[0]; got.ID != first || got.DeliveredAt != nil || got.ReadAt != nil {
		t.Fatal(got)
	}
	one := api.ListInput{Limit: new(1)}
	delivered := page(t, human, true, one, 1)[0]
	if delivered.ID != first || delivered.DeliveredAt == nil || delivered.ReadAt != nil {
		t.Fatal(delivered)
	}
	if got := page(t, human, true, one, 1)[0]; got.DeliveredAt == nil || !got.DeliveredAt.Equal(*delivered.DeliveredAt) {
		t.Fatal(got)
	}
	sent := page(t, from, false, all, 3)
	if sent[0].DeliveredAt == nil || sent[2].DeliveredAt != nil {
		t.Fatal(sent)
	}
	read, err := api.Read(human, first)
	if err != nil || read.ReadAt == nil || read.DeliveredAt == nil || !read.DeliveredAt.Equal(*delivered.DeliveredAt) || read.ReadAt.Before(*read.DeliveredAt) {
		t.Fatal(read, err)
	}
	again, err := api.Read(human, first)
	if err != nil || again.ReadAt == nil || !again.ReadAt.Equal(*read.ReadAt) {
		t.Fatal(again, err)
	}
	if got := page(t, human, true, api.ListInput{After: first}, 1)[0]; got.ID != second {
		t.Fatal(got)
	}
	page(t, human, true, all, 1)
	if got := page(t, from, false, all, 3)[0]; got.ReadAt == nil || !got.ReadAt.Equal(*read.ReadAt) {
		t.Fatal(got)
	}
}

func TestPrivateAttachments(t *testing.T) {
	r, _ := start(t, demo.FreshDatabase(t), "primary", messages.Config{Resolve: func(modkit.Context, string) ([]string, error) { return []string{person, agent}, nil }})
	from, human, bot := client{r, sender}, client{r, person}, client{r, agent}
	// Two copies of a full-size attachment would overflow a relay response if
	// send or list returned the file contents instead of metadata.
	big := api.Upload{Name: "sample.bin", Data: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 512*1024))}
	small := api.Upload{Name: "note.txt", Data: "aGk="}
	send := api.SendInput{To: "group:team", Body: "review", Attachments: []api.Upload{big, small}}
	_, err := api.Send(from, send)
	reject(t, err, "invalid_input")
	send.Attachments = []api.Upload{big}
	copies, err := api.Send(from, send)
	if err != nil || len(copies) != 2 {
		t.Fatal(err, len(copies))
	}
	first := copies[0].ID
	for _, c := range []client{human, from} {
		got, err := api.Download(c, api.DownloadInput{ID: first})
		if err != nil || got != big {
			t.Fatalf("download for %s: %v, %d encoded bytes", c.id, err, len(got.Data))
		}
	}
	for _, id := range []string{first, copies[1].ID} {
		_, err := api.Download(client{r, "key:two"}, api.DownloadInput{ID: id})
		reject(t, err, "not_found")
	}
	// Even a recipient of the same group send cannot use another copy.
	_, err = api.Download(bot, api.DownloadInput{ID: first})
	reject(t, err, "not_found")
	listed := page(t, from, false, api.ListInput{}, 2)
	if listed[0].DeliveredAt != nil || listed[0].ReadAt != nil {
		t.Fatal("download changed receipts")
	}
	inbox := page(t, human, true, api.ListInput{}, 1)
	for _, m := range []api.Message{copies[0], listed[1], inbox[0]} {
		if !slices.Equal(m.Attachments, []api.Attachment{{Name: big.Name, Size: 512 * 1024}}) {
			t.Fatal(m.Attachments)
		}
	}
	reply := api.ReplyInput{ID: first, Body: "done", Attachments: []api.Upload{small, small, small, small, small}}
	_, err = api.Reply(human, reply)
	reject(t, err, "invalid_input")
	reply.Attachments = []api.Upload{{Name: "zero", Data: "AA=="}, small}
	child, err := api.Reply(human, reply)
	if err != nil {
		t.Fatal(err)
	}
	get := api.DownloadInput{ID: child.ID, Index: 1}
	got, err := api.Download(from, get)
	if err != nil || got != small {
		t.Fatal(got, err)
	}
	_, err = api.Download(bot, get)
	reject(t, err, "not_found")
	get.Index = 2
	_, err = api.Download(from, get)
	reject(t, err, "not_found")
}

func TestReplyBounds(t *testing.T) {
	r, _ := start(t, demo.FreshDatabase(t), "primary", messages.Config{})
	a, b := client{r, sender}, client{r, person}
	asks, err := api.Ask(a, api.AskInput{To: person, Body: "ready?", MaxReplies: new(2)})
	if err != nil || len(asks) != 1 || asks[0].Kind != "ask" || asks[0].MaxReplies != 2 {
		t.Fatal(asks, err)
	}
	id := asks[0].ID
	results := make(chan error, 8)
	for range 8 {
		go func() { _, err := api.Reply(b, api.ReplyInput{ID: id, Body: "yes"}); results <- err }()
	}
	successes := 0
	for range 8 {
		if err := <-results; err != nil {
			reject(t, err, "not_found")
		} else {
			successes++
		}
	}
	if successes != 2 {
		t.Fatal(successes)
	}
	if got := page(t, a, false, api.ListInput{}, 3)[0]; got.ReplyCount != 2 {
		t.Fatal(got)
	}
	replies := page(t, a, true, api.ListInput{}, 2)
	for _, m := range replies {
		if m.ParentID != id || m.From != person || m.Invoker != person || m.To != sender || m.Kind != "reply" || m.Depth != 1 {
			t.Fatal(m)
		}
	}
	parent := replies[0]
	for depth := 2; depth <= 16; depth++ {
		c := client{r, parent.To}
		in := api.ReplyInput{ID: parent.ID, Body: "next"}
		child, err := api.Reply(c, in)
		if err != nil || child.ParentID != parent.ID || child.Depth != depth || child.To != parent.From {
			t.Fatal(child, err)
		}
		_, err = api.Reply(c, in)
		reject(t, err, "not_found")
		parent = child
	}
	if parent.MaxReplies != 0 {
		t.Fatal(parent)
	}
	_, err = api.Reply(client{r, parent.To}, api.ReplyInput{ID: parent.ID, Body: "too deep"})
	reject(t, err, "not_found")
	read, err := api.Read(b, id)
	if err != nil || read.DeliveredAt == nil || read.ReadAt == nil {
		t.Fatal(read, err)
	}
}
