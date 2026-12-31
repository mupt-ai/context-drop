package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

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
