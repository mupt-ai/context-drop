package identity

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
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

// signedVector is an owner assertion Context Drop's server signs with the secret "shared" (its test
// signs the same statement to the same string), so the two sides can't drift apart.
const signedVector = "v1.eyJhdWQiOiJiaWxsaW5nIiwidXNlciI6InVzcl9hZGEiLCJvcmciOiJhY21lIiwiY3JlYXRlZCI6IjIwMjYtMDMtMDFUMDk6MzA6MDAuMTIzNDU2Nzg5WiIsIm5vbmNlIjoibjEiLCJleHAiOjE3OTcyMDAwMDB9.nKG5wUKQLiy5kNuI78Su6bUg1wbqG8T22fViw_D4pPQ"

func TestAnOwnerAssertionIsTakenOnlyAsContextDropSignedIt(t *testing.T) {
	cd := ContextDrop{Token: "shared"}
	signed := sign("shared", `{"aud":"billing","user":"usr_ada","org":"acme","created":"2026-03-01T09:30:00.123456789Z","nonce":"n1","exp":1797200000}`)
	if signed != signedVector {
		t.Fatalf("signed %s", signed)
	}
	o, err := cd.Verify(context.Background(), signed)
	made := time.Date(2026, 3, 1, 9, 30, 0, 123456789, time.UTC)
	if err != nil || o.User != "usr_ada" || o.Org.ID != "acme" || !o.Org.Created.Equal(made) || o.Nonce != "n1" || o.Expires.Unix() != 1797200000 {
		t.Fatalf("Verify = %+v, %v", o, err)
	}
	body, _, _ := strings.Cut(strings.TrimPrefix(signed, "v1."), ".")
	for name, given := range map[string]string{
		"another secret's":   sign("other", `{"aud":"billing","user":"usr_ada","org":"acme","created":"2026-03-01T09:30:00Z","nonce":"n1","exp":1797200000}`),
		"for another reader": sign("shared", `{"aud":"console","user":"usr_ada","org":"acme","created":"2026-03-01T09:30:00Z","nonce":"n1","exp":1797200000}`),
		"changed":            "v1." + body[:len(body)-2] + "fQ." + strings.SplitN(signed, ".", 3)[2],
		"unsigned":           "v1." + body,
		"no version":         strings.TrimPrefix(signed, "v1."),
		"empty":              "",
	} {
		if _, err := cd.Verify(context.Background(), given); err == nil {
			t.Fatalf("%s: taken", name)
		}
	}
	// With no secret, nothing is taken.
	if _, err := (ContextDrop{}).Verify(context.Background(), signed); err == nil {
		t.Fatal("taken with no secret")
	}
}

// sign signs statement as Context Drop's server does.
func sign(token, statement string) string {
	body := base64.RawURLEncoding.EncodeToString([]byte(statement))
	m := hmac.New(sha256.New, assertionKey(token))
	m.Write([]byte("v1." + body))
	return "v1." + body + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
