package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/sdk"
)

const greetMethod = "greeter.greet"

func textMethod(name string) sdk.Method {
	return sdk.Method{Name: name, Input: json.RawMessage(`{"type":"string"}`), Output: json.RawMessage(`{"type":"string"}`)}
}

func providerFixture(t *testing.T, maxFrame int) (context.Context, *sdk.Client, *sdk.Client, *sdk.Client, *sdk.Client, *sdk.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	login := map[string]core.Identity{
		"alice":          {Namespace: "a", ID: "alice"},
		"guest":          {Namespace: "a", ID: "guest"},
		"bob":            {Namespace: "b", ID: "bob"},
		"greeter-secret": {Namespace: "a", ID: "greeter", Provider: true},
		"other-secret":   {Namespace: "b", ID: "greeter", Provider: true},
	}
	r := core.New(core.Config{
		Limits: core.Limits{Bytes: maxFrame},
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			if id, ok := login[token]; ok {
				return id, nil
			}
			return core.Identity{}, errors.New("unknown token")
		},
		Authorize: func(_ context.Context, subject core.Identity, a core.Access) bool {
			switch {
			case subject.Namespace != a.Owner.Namespace:
				return false
			case a.Action == "register":
				return subject.Provider && subject == a.Owner && strings.HasPrefix(a.Name, subject.ID+".")
			case a.Name == "greeter.greeted":
				return a.Action == "subscribe" && subject == a.Caller || a.Action == "publish" && a.Caller.ID == "alice" && (subject == a.Caller || subject == a.Owner)
			case strings.HasPrefix(a.Name, "greeter."):
				return a.Action == "invoke" && !subject.Provider && a.Owner.ID == "greeter"
			case a.Name == "host.status":
				return a.Action == "invoke" && (subject == a.Caller && subject.ID != "guest" || subject.Provider && subject.ID == "greeter")
			default:
				return false
			}
		},
	})
	t.Cleanup(func() { r.Close() })
	h := httptest.NewServer(r)
	t.Cleanup(h.Close)
	_, err := r.Register(core.Identity{Namespace: "a", ID: "host", Provider: true}, textMethod("host.status"), func(c *core.Call, _ json.RawMessage) (json.RawMessage, error) {
		a := c.Access()
		if len(a.Via) == 0 {
			return json.Marshal("up")
		}
		return json.Marshal(a.Caller.ID + " through " + a.Via[0].ID)
	})
	if err != nil {
		t.Fatal(err)
	}
	client := func(token string) *sdk.Client {
		c, err := sdk.New(h.URL, token)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	return ctx, client("alice"), client("guest"), client("bob"), client("greeter-secret"), client("other-secret")
}

func launchProvider(t *testing.T, ctx context.Context, c *sdk.Client, opts sdk.ProviderOptions, exports ...sdk.Export) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	done := make(chan error, 1)
	go func() { done <- c.ServeProvider(ctx, opts, exports...) }()
	return stop, done
}

func awaitMethod(t *testing.T, ctx context.Context, c *sdk.Client, name string, present bool) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		ms, err := c.Discover(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(ms, func(m sdk.Method) bool { return m.Name == name }) == present {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s (present=%v): %v", name, present, ctx.Err())
		case <-tick.C:
		}
	}
}

func await[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

func expectCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *sdk.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestProviderRollout(t *testing.T) {
	ctx, alice, guest, bob, provider, other := providerFixture(t, 0)
	started := make(chan struct{}, 1)
	stopped := make(chan struct{}, 1)
	for i, version := range []string{"v1", "v2", "v1"} {
		stop, done := launchProvider(t, ctx, provider, sdk.ProviderOptions{}, sdk.Export{
			Method: textMethod(greetMethod),
			Handle: func(call *sdk.ProviderCall, input json.RawMessage) (json.RawMessage, error) {
				switch string(input) {
				case `"wait"`:
					started <- struct{}{}
					<-call.Context().Done()
					stopped <- struct{}{}
					return nil, call.Context().Err()
				case `"nested"`:
					return call.Invoke("host.status", input)
				case `"event"`:
					return input, call.Publish("greeter.greeted", input)
				case `"large-result"`, `"large-child"`:
					large, err := json.Marshal(strings.Repeat("x", 1<<20))
					if err != nil || string(input) == `"large-result"` {
						return large, err
					}
					return call.Invoke("host.status", large)
				default:
					return json.Marshal(version)
				}
			},
		}, sdk.Export{Method: sdk.Method{Name: "greeter.greeted", Event: true, Input: json.RawMessage(`{"type":"string"}`)}})
		awaitMethod(t, ctx, alice, greetMethod, true)
		if v, err := sdk.Call[string](ctx, alice, greetMethod, "hello"); err != nil || v != version {
			t.Fatalf("invoke: %q, %v; want %s", v, err, version)
		}
		if i == 0 {
			awaitMethod(t, ctx, bob, greetMethod, false)
			_, err := bob.Invoke(ctx, greetMethod, "hello")
			expectCode(t, err, "denied")
			launchProvider(t, ctx, other, sdk.ProviderOptions{}, sdk.Export{
				Method: textMethod(greetMethod),
				Handle: func(call *sdk.ProviderCall, _ json.RawMessage) (json.RawMessage, error) {
					return json.Marshal(call.Access().Caller.Namespace)
				},
			})
			awaitMethod(t, ctx, bob, greetMethod, true)
			if v, err := sdk.Call[string](ctx, bob, greetMethod, "hello"); err != nil || v != "b" {
				t.Fatalf("namespace b: %q, %v", v, err)
			}
			if v, err := sdk.Call[string](ctx, alice, greetMethod, "nested"); err != nil || v != "alice through greeter" {
				t.Fatalf("nested provenance: %q, %v", v, err)
			}
			_, err = guest.Invoke(ctx, greetMethod, "nested")
			expectCode(t, err, "denied")
			awaitMethod(t, ctx, alice, "greeter.greeted", true)
			sub, err := alice.Subscribe(ctx, "greeter.greeted")
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Close()
			if _, err := alice.Invoke(ctx, greetMethod, "event"); err != nil {
				t.Fatal(err)
			}
			event, err := sub.Next(ctx)
			if err != nil || event.Access.Owner.ID != "greeter" || event.Access.Caller.ID != "alice" || string(event.Input) != `"event"` {
				t.Fatalf("nested event: %+v, %v", event, err)
			}

			// An oversized result or child request is a call failure, not a
			// disconnect that takes every export offline.
			for _, input := range []string{"large-result", "large-child"} {
				_, err := alice.Invoke(ctx, greetMethod, input)
				expectCode(t, err, "frame_too_large")
				if v, err := sdk.Call[string](ctx, alice, greetMethod, "hello"); err != nil || v != "v1" {
					t.Fatalf("provider unavailable after %s: %q, %v", input, v, err)
				}
			}

			// A competing provider cannot take the live name, and its earlier
			// successful registration is removed when setup fails.
			unused := func(_ *sdk.ProviderCall, b json.RawMessage) (json.RawMessage, error) { return b, nil }
			err = provider.ServeProvider(ctx, sdk.ProviderOptions{}, sdk.Export{Method: textMethod("greeter.partial"), Handle: unused}, sdk.Export{Method: textMethod(greetMethod), Handle: unused})
			expectCode(t, err, "conflict")
			awaitMethod(t, ctx, alice, "greeter.partial", false)
			if v, err := sdk.Call[string](ctx, alice, greetMethod, "hello"); err != nil || v != "v1" {
				t.Fatalf("conflict replaced original: %q, %v", v, err)
			}

			// Caller cancellation reaches the handler without killing its socket.
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			callDone := make(chan error, 1)
			go func() { _, err := alice.Invoke(callCtx, greetMethod, "wait"); callDone <- err }()
			await(t, ctx, started)
			cancel()
			if err := await(t, ctx, callDone); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			await(t, ctx, stopped)

			// Disconnect instead with a live call and confirm bounded failure.
			go func() { _, err := alice.Invoke(ctx, greetMethod, "wait"); callDone <- err }()
			await(t, ctx, started)
			stop()
			expectCode(t, await(t, ctx, callDone), "unavailable")
			await(t, ctx, stopped)
		}
		stop()
		if err := await(t, ctx, done); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		awaitMethod(t, ctx, alice, greetMethod, false)
		if v, err := sdk.Call[string](ctx, bob, greetMethod, "hello"); err != nil || v != "b" {
			t.Fatalf("rollout affected namespace b: %q, %v", v, err)
		}
		if v, err := sdk.Call[string](ctx, alice, "host.status", ""); err != nil || v != "up" {
			t.Fatalf("unrelated handler unavailable: %q, %v", v, err)
		}
	}
}

func TestProviderCustomFrameLimit(t *testing.T) {
	const maxFrame = 8 << 20
	ctx, alice, _, _, provider, _ := providerFixture(t, maxFrame)
	stop, done := launchProvider(t, ctx, provider, sdk.ProviderOptions{MaxFrameBytes: maxFrame}, sdk.Export{
		Method: textMethod(greetMethod),
		Handle: func(_ *sdk.ProviderCall, b json.RawMessage) (json.RawMessage, error) {
			if len(b) != (5<<20)+2 {
				return nil, errors.New("unexpected input size")
			}
			return json.Marshal("received")
		},
	})
	awaitMethod(t, ctx, alice, greetMethod, true)
	if v, err := sdk.Call[string](ctx, alice, greetMethod, strings.Repeat("x", 5<<20)); err != nil || v != "received" {
		t.Fatalf("custom frame: %q, %v", v, err)
	}
	stop()
	if err := await(t, ctx, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
