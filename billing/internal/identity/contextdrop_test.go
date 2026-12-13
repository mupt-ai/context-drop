package identity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestContextDropIsKnownByTheSecretBothKeep(t *testing.T) {
	cd := ContextDrop{Token: "shared"}
	for given, ok := range map[string]bool{"Bearer shared": true, "Bearer wrong": false, "": false} {
		r := httptest.NewRequest("POST", "/v1/usage", nil)
		if given != "" {
			r.Header.Set("Authorization", given)
		}
		if _, err := cd.Caller(r); (err == nil) != ok {
			t.Fatalf("%q: %v", given, err)
		}
	}
	// With no secret, nothing is admitted.
	r := httptest.NewRequest("POST", "/v1/usage", nil)
	r.Header.Set("Authorization", "Bearer ")
	if _, err := (ContextDrop{}).Caller(r); err == nil {
		t.Fatal("admitted with no secret")
	}
}

func TestContextDropSaysWhetherAnOrgIsThere(t *testing.T) {
	made := time.Date(2026, 3, 1, 9, 30, 0, 123456789, time.UTC)
	answer := `{"exists":true}`
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer shared" || r.URL.Path != "/v1/billing/orgs/acme" || r.URL.Query().Get("created") != "2026-03-01T09:30:00.123456789Z" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	cd := ContextDrop{URL: srv.URL, Token: "shared"}
	ctx := context.Background()
	if there, err := cd.Exists(ctx, Org{ID: "acme", Created: made}); err != nil || !there {
		t.Fatalf("there: %v %v", there, err)
	}
	answer = `{"exists":false}`
	if there, err := cd.Exists(ctx, Org{ID: "acme", Created: made}); err != nil || there {
		t.Fatalf("gone: %v %v", there, err)
	}
	// Anything but a clear answer is no answer: an org is never taken for gone on it.
	for _, a := range []string{`{}`, `not json`} {
		answer = a
		if _, err := cd.Exists(ctx, Org{ID: "acme", Created: made}); err == nil {
			t.Fatalf("%s taken as an answer", a)
		}
	}
	status = http.StatusServiceUnavailable
	if _, err := cd.Exists(ctx, Org{ID: "acme", Created: made}); err == nil {
		t.Fatal("a 503 taken as an answer")
	}
}
