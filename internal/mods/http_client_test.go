package mods

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHTTPClientTimesOutAgainstHungServer(t *testing.T) {
	release := make(chan struct{})

	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/orgs/bodyhang/mods" {
			// Write headers immediately, then stall mid-body.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"name":`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	// t.Cleanup runs LIFO: close release first so hung.Close returns immediately.
	t.Cleanup(hung.Close)
	t.Cleanup(func() { close(release) })

	client := &HTTPClient{
		BaseURL:        hung.URL,
		Secret:         "secret",
		Timeout:        80 * time.Millisecond,
		RequestTimeout: 80 * time.Millisecond,
	}

	assertTimedOut := func(name string, fn func() error) {
		t.Helper()
		start := time.Now()
		err := fn()
		elapsed := time.Since(start)
		var me *Error
		if !errors.As(err, &me) || me.Code != "unavailable" {
			t.Fatalf("%s: err = %v, want *Error{Code: unavailable}", name, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("%s took %s, expected prompt timeout", name, elapsed)
		}
	}

	// Non-Call request against hung headers.
	assertTimedOut("List", func() error {
		_, err := client.List(context.Background(), "acme")
		return err
	})

	// Describe request against hung headers.
	assertTimedOut("Describe", func() error {
		_, err := client.Describe(context.Background(), "export default {}", nil)
		return err
	})

	// Call request against hung headers (applies CallTimeout + margin).
	assertTimedOut("Call", func() error {
		_, err := client.Call(context.Background(), "acme", "stuck", json.RawMessage(`{}`), Caller{Kind: "machine", Machine: "laptop"}, 0)
		return err
	})

	// Hung response body after 200 headers.
	assertTimedOut("List body hang", func() error {
		_, err := client.List(context.Background(), "bodyhang")
		return err
	})

	// Hung metadata server during IAM auth.
	on := true
	iamClient := &HTTPClient{
		BaseURL:        hung.URL,
		Secret:         "secret",
		IAMAuth:        &on,
		MetadataURL:    hung.URL,
		RequestTimeout: 80 * time.Millisecond,
	}
	assertTimedOut("IAM metadata hang", func() error {
		_, err := iamClient.List(context.Background(), "acme")
		return err
	})
}
