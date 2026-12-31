package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"contextdrop.dev/context-drop/e2e/internal/harness"
	counter "contextdrop.dev/context-drop/mods/counter/api"
	people "contextdrop.dev/context-drop/mods/people/api"
	"contextdrop.dev/context-drop/sdk"
)

func client(t *testing.T, endpoint, token string) *sdk.Client {
	t.Helper()
	c, err := sdk.New(endpoint, token)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func demo(t *testing.T, db string) *sdk.Client {
	t.Helper()
	dir := harness.Build(t, "../../cmd/modkit-demo")
	var args []string
	if db != "" {
		args = append(args, "-postgres")
	}
	endpoint, _ := harness.Start(t, filepath.Join(dir, "modkit-demo"), []string{"CDROP_RELAY_TOKEN=synthetic", "DATABASE_URL=" + db}, args...)
	return client(t, endpoint, "synthetic")
}

func code(t *testing.T, err error, want string) {
	t.Helper()
	var e *sdk.Error
	if !errors.As(err, &e) || e.Code != want {
		t.Fatalf("expected %s, got %v", want, err)
	}
}

func TestCounter(t *testing.T) {
	c := demo(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	methods, err := c.Discover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range methods {
		if m.Name != counter.IncrementMethod && m.Name != counter.IncrementedEvent {
			t.Fatalf("unexpected visible method %s", m.Name)
		}
	}
	m, err := c.Schema(ctx, counter.IncrementMethod)
	if err != nil || m.Event || !json.Valid(m.Input) || !json.Valid(m.Output) {
		t.Fatalf("method %+v: %v", m, err)
	}
	event, err := c.Schema(ctx, counter.IncrementedEvent)
	if err != nil || !event.Event || !json.Valid(event.Input) || len(event.Output) != 0 {
		t.Fatalf("event %+v: %v", event, err)
	}
	if _, err := c.Schema(ctx, "storage.get"); err == nil {
		t.Fatal("private storage visible")
	}
	_, err = c.Invoke(ctx, "storage.get", struct{}{})
	code(t, err, "denied")
	_, err = c.Invoke(ctx, m.Name, "wrong shape")
	code(t, err, "invalid_input")
	code(t, c.Publish(ctx, event.Name, 42), "denied")
	_, err = c.Subscribe(ctx, m.Name)
	code(t, err, "denied")

	sub, err := c.Subscribe(ctx, event.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	wait, stop := context.WithCancel(ctx)
	stop()
	if _, err := sub.Next(wait); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait: %v", err)
	}
	n, err := counter.Increment(c.Invoker(ctx))
	if err != nil || n != 1 {
		t.Fatalf("counter %d: %v", n, err)
	}
	got, err := sub.Next(ctx)
	if err != nil || got.Name != event.Name || string(got.Input) != "1" || got.Access.Caller.ID != "client" || len(got.Access.Via) != 1 || got.Access.Via[0].ID != "counter" || got.Access.Owner.ID != "counter" {
		t.Fatalf("event %+v: %v", got, err)
	}
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Next(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("closed subscription: %v", err)
	}
	raw, err := c.Invoke(ctx, m.Name, json.RawMessage(`{}`))
	if err != nil || string(raw) != "2" {
		t.Fatalf("raw result %s: %v", raw, err)
	}
}

func TestPeople(t *testing.T) {
	c := demo(t, harness.FreshDatabase(t))
	ctx := t.Context()
	p, err := people.Create(c.Invoker(ctx), people.CreateInput{Name: "Synthetic Ada", Email: "ADA@example.invalid"})
	if err != nil || p.ID == "" || p.Email != "ada@example.invalid" {
		t.Fatalf("create %+v: %v", p, err)
	}
	got, err := sdk.Call[people.Person](ctx, c, people.GetMethod, people.ByID{ID: p.ID})
	if err != nil || got.ID != p.ID || got.Name != p.Name {
		t.Fatalf("get %+v: %v", got, err)
	}
	if _, err := people.Delete(c.Invoker(ctx), p.ID); err != nil {
		t.Fatal(err)
	}
	_, err = people.Get(c.Invoker(ctx), p.ID)
	code(t, err, "not_found")
}
