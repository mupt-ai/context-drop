package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/mods/auth"
)

func TestBrowserCredentialExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s Server
		const person = "person:alice"
		connect := func(id string, ttl time.Duration) context.Context {
			t.Helper()
			r, done := s.sockets.track(httptest.NewRequest("GET", "/ws", nil))
			t.Cleanup(done)
			ctx := r.Context()
			c := auth.Credential{IdentityID: person, ID: id, Kind: "session", ExpiresAt: time.Now().Add(ttl)}
			if err := s.initialize(ctx, c, ""); err != nil {
				t.Fatal(err)
			}
			if err := s.sockets.bind(ctx, ctx.Value(leaseKey{}).(*lease), c, ""); err != nil {
				t.Fatal(err)
			}
			return ctx
		}
		long := connect("long", time.Hour)
		short := connect("short", time.Minute)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if short.Err() == nil || long.Err() != nil || !s.isActive(person) {
			t.Fatal("only the shorter session should expire")
		}
		s.revoke(person, "long")
		if long.Err() == nil || s.isActive(person) {
			t.Fatal("expired session kept person active after last revocation")
		}
	})
}

func TestWebSocketBindFailureStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"deadline", 503},
		{"canceled", 503},
		{"expired", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sockets sockets
			req, done := sockets.track(httptest.NewRequest("GET", "/ws", nil))
			defer done()
			req.Header.Set("Authorization", "Bearer fixture")
			relay := core.New(core.Config{Authenticate: func(ctx context.Context, _ string) (core.Identity, error) {
				cred := auth.Credential{ID: "key", ExpiresAt: time.Now().Add(time.Hour)}
				switch tc.name {
				case "deadline":
					expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
					defer cancel()
					ctx = expired
				case "canceled":
					canceled, cancel := context.WithCancel(ctx)
					cancel()
					ctx = canceled
				case "expired":
					cred.ExpiresAt = time.Now().Add(-time.Second)
				}
				return core.Identity{Namespace: namespace, ID: "key:fixture"}, sockets.bind(ctx, ctx.Value(leaseKey{}).(*lease), cred, "")
			}})
			defer relay.Close()
			res := httptest.NewRecorder()
			relay.ServeHTTP(res, req)
			if res.Code != tc.want || res.Body.Len() != 0 {
				t.Fatalf("got %d with %d body bytes, want empty %d", res.Code, res.Body.Len(), tc.want)
			}
		})
	}
}
