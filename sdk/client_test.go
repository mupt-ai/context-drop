package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"contextdrop.dev/context-drop/sdk"
)

func TestClientBoundary(t *testing.T) {
	for _, url := range []string{"http://example.invalid", "https://user@example.invalid", "https://example.invalid/?q=1", "https://example.invalid/#fragment"} {
		if _, err := sdk.New(url, "demo"); err == nil {
			t.Errorf("accepted %s", url)
		}
	}
	for _, token := range []string{"", "two words", "demo\r\n"} {
		if _, err := sdk.New("https://example.invalid", token); err == nil {
			t.Error("accepted invalid token")
		}
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer demo" {
			t.Error("missing bearer")
		}
		switch r.URL.Path {
		case "/prefix/discover":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		case "/prefix/invoke":
			_, _ = w.Write([]byte(`{"op":"result"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	c, err := sdk.New(server.URL+"/prefix/", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Discover(t.Context()); err == nil {
		t.Error("accepted redirect")
	}
	if _, err := c.Invoke(t.Context(), "demo.call", struct{}{}); err == nil {
		t.Error("accepted missing result")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Discover(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if requests.Load() != 2 {
		t.Errorf("got %d requests", requests.Load())
	}
}
