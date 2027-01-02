package messages_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages"
	"contextdrop.dev/context-drop/mods/messages/api"
	"contextdrop.dev/context-drop/mods/storage"
	"github.com/jackc/pgx/v5"
)

func retryDatabase(t *testing.T, repeatableRead bool) string {
	t.Helper()
	base := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if base == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to run message retry integration")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("expected a Postgres test URL")
	}
	name := "cd_test_retry_" + strings.ToLower(rand.Text())
	u.Path = "/" + name
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil || cfg.Database != name {
		t.Fatal("cannot select isolated test database")
	}
	conn, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})
	if repeatableRead {
		if _, err := conn.Exec(t.Context(), "ALTER DATABASE "+name+" SET default_transaction_isolation TO 'repeatable read'"); err != nil {
			t.Fatal(err)
		}
	}
	return u.String()
}

func retryRelay(t *testing.T, db, namespace string, notices *atomic.Int32) (*core.Runtime, func()) {
	t.Helper()
	return messageRelay(t, db, namespace, messages.Config{Notify: func(context.Context, messages.Notification) error {
		notices.Add(1)
		return nil
	}})
}

func messageRelay(t *testing.T, db, namespace string, cfg messages.Config) (*core.Runtime, func()) {
	t.Helper()
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			return core.Identity{Namespace: namespace, ID: token}, nil
		},
		Authorize: func(_ context.Context, _ core.Identity, a core.Access) bool {
			return a.Owner.ID != "storage" || len(a.Via) > 0 && a.Via[len(a.Via)-1].ID == api.Name
		},
	})
	h := modkit.NewHost(r, namespace)
	stop := sync.OnceFunc(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
		r.Close()
	})
	t.Cleanup(stop)
	if err := h.Install(storage.Postgres(db, namespace, storage.Schema{
		Mod: api.Name, Migrations: messages.Migrations(), Statements: messages.Statements(),
	}), messages.New(cfg)); err != nil {
		t.Fatal(err)
	}
	return r, stop
}

type retryClient struct {
	relay *core.Runtime
	id    string
}

func (c retryClient) Invoke(method string, in json.RawMessage) (json.RawMessage, error) {
	b, err := json.Marshal(core.Request{Name: method, Input: in})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "POST", "/invoke", bytes.NewReader(b))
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

func TestDirectSendRetry(t *testing.T) {
	t.Run("default", func(t *testing.T) { testDirectSendRetry(t, false) })
	t.Run("repeatable_read", func(t *testing.T) { testDirectSendRetry(t, true) })
}

func testDirectSendRetry(t *testing.T, repeatableRead bool) {
	db := retryDatabase(t, repeatableRead)
	var notices atomic.Int32
	left, stopLeft := retryRelay(t, db, "primary", &notices)
	right, stopRight := retryRelay(t, db, "primary", &notices)
	const sender, recipient = "person:sender", "person:recipient"
	// Exercise the legacy request-id spelling at the public boundary.
	type request struct {
		api.SendInput
		ClientID string `json:"client_id,omitempty"`
	}
	original := request{
		SendInput: api.SendInput{To: recipient, Body: "hello", Attachments: []api.Upload{
			{Name: "a.txt", Data: "aGk="}, {Name: "b.txt", Data: "Ynll"},
		}},
		ClientID: "0123456789abcdef0123456789abcdef",
	}
	send := func(c retryClient, in request) ([]api.Message, error) {
		return modkit.Invoke[[]api.Message](c, api.SendMethod, in)
	}
	one := func(rows []api.Message, err error) api.Message {
		t.Helper()
		if err != nil || len(rows) != 1 || rows[0].ID == "" {
			t.Fatalf("expected one sent message, got %+v (%v)", rows, err)
		}
		return rows[0]
	}
	type attempt struct {
		rows []api.Message
		err  error
	}
	const attempts = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]attempt, attempts)
	replicas := []*core.Runtime{left, right}
	for i := range results {
		wg.Go(func() {
			<-start
			results[i].rows, results[i].err = send(retryClient{replicas[i%len(replicas)], sender}, original)
		})
	}
	close(start)
	wg.Wait()
	var sent api.Message
	for i, res := range results {
		m := one(res.rows, res.err)
		if i == 0 {
			sent = m
		}
		if m.ID != sent.ID || m.Body != original.Body || m.From != sender || m.To != recipient {
			t.Fatalf("retry returned a different message: %+v, first %+v", m, sent)
		}
	}
	stopLeft()
	stopRight()

	// A new relay and pool can resolve the original request from the database.
	reopened, _ := retryRelay(t, db, "primary", &notices)
	from := retryClient{reopened, sender}
	if replay := one(send(from, original)); replay.ID != sent.ID || !replay.CreatedAt.Equal(sent.CreatedAt) {
		t.Fatalf("replay after restart: %+v, first %+v", replay, sent)
	}
	for _, change := range []struct {
		name string
		edit func(*request)
	}{
		{"body", func(in *request) { in.Body += "!" }},
		{"file name", func(in *request) { in.Attachments[0].Name = "different.txt" }},
		{"file bytes of same size", func(in *request) { in.Attachments[0].Data = "eXo=" }},
		{"file order", func(in *request) { in.Attachments[0], in.Attachments[1] = in.Attachments[1], in.Attachments[0] }},
	} {
		t.Run(change.name, func(t *testing.T) {
			in := original
			in.Attachments = slices.Clone(in.Attachments)
			change.edit(&in)
			_, err := send(from, in)
			var e *core.Error
			if !errors.As(err, &e) || e.Code != "conflict" {
				t.Fatalf("expected conflict, got %v", err)
			}
		})
	}
	receiver := retryClient{reopened, recipient}
	rows, err := api.List(receiver, api.ListInput{})
	if err != nil || len(rows) != 1 || rows[0].ID != sent.ID || notices.Load() != 1 {
		t.Fatalf("expected one message and one wakeup; list %+v (%v), wakeups %d", rows, err, notices.Load())
	}
	got, err := api.Download(receiver, api.DownloadInput{ID: sent.ID})
	if err != nil || got != original.Attachments[0] {
		t.Fatalf("original attachment: %+v (%v)", got, err)
	}

	other, _ := retryRelay(t, db, "other", &notices)
	changed := original
	changed.Body = "independent send"
	changed.Attachments = nil
	byOrg := one(send(retryClient{other, sender}, changed))
	another := retryClient{reopened, "person:another"}
	bySender := one(send(another, changed))
	if replay := one(send(another, changed)); replay.ID != bySender.ID {
		t.Fatalf("replay without attachments: %+v, first %+v", replay, bySender)
	}
	changed.To = another.id
	byRecipient := one(send(from, changed))
	for _, m := range []api.Message{byOrg, bySender, byRecipient} {
		if m.ID == sent.ID || m.Body != changed.Body {
			t.Fatalf("request ID crossed conversation scope: %+v", m)
		}
	}

	bad := original
	bad.ClientID = strings.ToUpper(bad.ClientID)
	_, err = send(from, bad)
	var e *core.Error
	if !errors.As(err, &e) || e.Code != "invalid_input" {
		t.Fatalf("expected invalid_input for uppercase request ID, got %v", err)
	}

	original.ClientID = ""
	first := one(send(from, original))
	second := one(send(from, original))
	rows, err = api.List(receiver, api.ListInput{})
	if err != nil || len(rows) != 4 || rows[2].ID != first.ID || rows[3].ID != second.ID || first.ID == second.ID {
		t.Fatalf("expected both unkeyed sends in the mailbox: %+v (%v)", rows, err)
	}
}
